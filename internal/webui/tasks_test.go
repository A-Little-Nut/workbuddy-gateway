package webui

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.nite07.com/nite/workbuddy-gateway/internal/auth"
	"git.nite07.com/nite/workbuddy-gateway/internal/pool"
	"git.nite07.com/nite/workbuddy-gateway/internal/store"
	"git.nite07.com/nite/workbuddy-gateway/internal/tasks"
	"git.nite07.com/nite/workbuddy-gateway/internal/upstream"
)

// ---- fixture ----------------------------------------------------------

// startTaskUpstream answers the two billing calls a check-in task makes. The
// balance map holds the post-check-in figure, so a test can assert the delta
// the run record carries.
func startTaskUpstream(t *testing.T, balance map[string]int64) *upstream.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uid := r.Header.Get("X-User-Id")
		left, known := balance[uid]
		switch r.URL.Path {
		case "/v2/billing/meter/daily-checkin":
			if !known {
				http.Error(w, `{"code":401,"msg":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"code":0,"msg":"ok","data":{}}`))
		case "/v2/billing/meter/get-user-resource":
			if !known {
				http.Error(w, `{"code":401,"msg":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
			fmt.Fprintf(w, `{"code":0,"data":{"Response":{"Data":{"Accounts":[{"CapacitySize":10000,"CapacityRemain":%d,"CapacityUsed":%d}]}}}}`,
				left, 10000-left)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	up := upstream.New()
	up.BillingBaseCN = srv.URL
	return up
}

// tasksFixture wires the real task executor behind the UI server: temporary
// auth directory and scripts, a fake billing upstream, a temporary store. The
// run-button tests therefore take the same path production takes.
func tasksFixture(t *testing.T) (*Server, *pool.Pool, *store.Store) {
	t.Helper()
	authDir := t.TempDir()
	writeAccountFile(t, authDir, "acc-1", "猫猫头", auth.RealmCN)
	writeAccountFile(t, authDir, "acc-2", "work-2", auth.RealmCN)
	p := syncPool(t, authDir)
	p.SetCredits("acc-1", 500)
	p.SetCredits("acc-2", 1500)

	scriptDir := t.TempDir()
	script := `function run(ctx) { var r = checkin(); return {ok: r.ok}; }`
	if err := os.WriteFile(filepath.Join(scriptDir, "checkin.js"), []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	// The reward is +800 for both accounts, so the delta is checkable.
	up := startTaskUpstream(t, map[string]int64{"acc-1": 1300, "acc-2": 2300})

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sched := tasks.New(tasks.Options{
		Dir:      scriptDir,
		AuthDir:  authDir,
		Hours:    map[string][]int{"checkin": {9, 21}, "activity": {10}, "keepalive": {22}},
		Pool:     p,
		Upstream: up,
		Store:    st,
	})
	s := newPageServer(t, p, Options{AuthDir: authDir, Store: st, Tasks: sched})
	return s, p, st
}

// taskCookie logs in and returns the cookie plus the CSRF token the action
// forms carry.
func taskCookie(t *testing.T, s *Server) (*http.Cookie, string) {
	t.Helper()
	cookie := login(t, s)
	sess, ok := s.parseSession(cookie.Value)
	if !ok {
		t.Fatal("session did not verify")
	}
	return cookie, sess.csrf
}

// afterMarker returns the part of body from marker onwards, which isolates one
// fragment when the page renders two similar tables.
func afterMarker(body, marker string) string {
	_, rest, ok := strings.Cut(body, marker)
	if !ok {
		return ""
	}
	return rest
}

// ---- page -------------------------------------------------------------

func TestTasksPageRendersCardsTablesAndSchedule(t *testing.T) {
	s, _, st := tasksFixture(t)
	now := time.Now()
	if err := st.AppendRuns([]store.Run{
		{At: now.Add(-2 * time.Hour), Task: "activity", Account: "acc-2", OK: true, Elapsed: 412},
		{At: now.Add(-time.Hour), Task: "checkin", Account: "acc-1", OK: true, Elapsed: 651, Delta: 800},
		{At: now.Add(-59 * time.Minute), Task: "checkin", Account: "acc-2", OK: false, Elapsed: 120, Detail: "401 unauthorized"},
	}); err != nil {
		t.Fatal(err)
	}

	cookie := login(t, s)
	rec := get(t, s, "/ui/tasks", cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	body = decodeHTML(body)
	for _, want := range []string{
		"<h1>任务</h1>",
		`data-page="tasks"`,
		// three cards
		`data-task-card="checkin"`, `data-task-card="activity"`, `data-task-card="keepalive"`,
		"每日签到", "活跃上报", "令牌保活",
		"已排程",
		// per-card actions
		`data-on-click="@post('/ui/tasks/checkin/run'`,
		`data-on-click="@get('/ui/tasks/checkin/config')"`,
		`data-on-click="@post('/ui/tasks/keepalive/run'`,
		// the execution-time card
		"执行时间",
		"09:00", "21:00", "10:00", "22:00",
		"抖动：0–15 分钟",
		// record tables
		"签到记录", "执行记录",
		"401 unauthorized",
		"+800",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("tasks page missing %q", want)
		}
	}
	if strings.Contains(body, "hx-") {
		t.Fatal("tasks page still carries htmx attributes")
	}

	// The execution-record table is newest first: the failed acc-2 check-in is
	// the most recent run, so it must appear before acc-1 in that table.
	runsTable := afterMarker(body, `id="tasks-runs"`)
	if runsTable == "" {
		t.Fatal("no execution-record table in the page")
	}
	if i, j := strings.Index(runsTable, "acc-2"), strings.Index(runsTable, "acc-1"); i < 0 || j < 0 || i > j {
		t.Fatalf("execution records are not newest first (acc-2 at %d, acc-1 at %d)", i, j)
	}
}

func TestTasksPageEmptyHistory(t *testing.T) {
	s, _, _ := tasksFixture(t)
	cookie := login(t, s)
	body := get(t, s, "/ui/tasks", cookie).Body.String()
	for _, want := range []string{
		"还没有执行记录",
		"任务每次执行完都会写入一条；点卡片上的「立即执行」跑一次。",
		"还没有签到记录",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("empty tasks page missing %q", want)
		}
	}
	if strings.Contains(body, "<tbody>") {
		t.Fatal("empty history still rendered a table")
	}
}

// TestTasksPageWithoutExecutorStatesTheGap keeps a UI-only deployment honest:
// the run buttons are disabled and the cards say why.
func TestTasksPageWithoutExecutorStatesTheGap(t *testing.T) {
	authDir := t.TempDir()
	writeAccountFile(t, authDir, "acc-1", "猫猫头", auth.RealmCN)
	p := syncPool(t, authDir)
	s := newPageServer(t, p, Options{AuthDir: authDir})
	cookie := login(t, s)
	body := get(t, s, "/ui/tasks", cookie).Body.String()
	body = decodeHTML(body)
	for _, want := range []string{
		"未接入",
		"执行器未接入：无法执行",
		`disabled`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("unwired tasks page missing %q", want)
		}
	}
	if strings.Contains(body, `data-on-click="@post('/ui/tasks/checkin/run'`) {
		t.Fatal("unwired page still offers a run action")
	}
}

// ---- run action -------------------------------------------------------

func TestTasksRunReturnsSSEAndRecordsOneRunPerAccount(t *testing.T) {
	s, _, st := tasksFixture(t)
	cookie, csrf := taskCookie(t, s)

	before, err := st.Runs(0)
	if err != nil {
		t.Fatal(err)
	}
	rec := postDatastar(t, s, cookie, "/ui/tasks/checkin/run", url.Values{"csrf": {csrf}})
	events := assertSSEResponse(t, rec)

	alert := patchFor(t, events, "#tasks-alert")
	if got := alert.fields["fragments"]; !strings.Contains(got, "已完成每日签到：2 个账号，成功 2 个，失败 0 个。") {
		t.Fatalf("alert = %q, want the completed summary", got)
	}
	// The two record tables and the cards are refreshed in the same batch.
	for _, selector := range []string{"#tasks-cards", "#tasks-runs", "#tasks-checkins"} {
		patch := patchFor(t, events, selector)
		if patch.fields["mergeMode"] != "outer" {
			t.Fatalf("%s merge mode = %q, want outer", selector, patch.fields["mergeMode"])
		}
	}
	checkins := patchFor(t, events, "#tasks-checkins").fields["fragments"]
	if !strings.Contains(checkins, "猫猫头") || !strings.Contains(checkins, "+800") {
		t.Fatalf("check-in table does not show the new rows: %s", checkins)
	}
	if strings.Contains(checkins, "<html") || strings.Contains(checkins, "<!doctype") {
		t.Fatal("record patch contains a whole document")
	}
	runsTable := patchFor(t, events, "#tasks-runs").fields["fragments"]
	if !strings.Contains(runsTable, "每日签到") || !strings.Contains(runsTable, "成功") {
		t.Fatalf("execution table does not show the new rows: %s", runsTable)
	}

	after, err := st.Runs(0)
	if err != nil {
		t.Fatal(err)
	}
	if len(after)-len(before) != 2 {
		t.Fatalf("store grew by %d runs, want 2", len(after)-len(before))
	}
	for _, run := range after {
		if run.Task != "checkin" || !run.OK || run.Delta != 800 {
			t.Fatalf("run = %+v, want a successful check-in with an 800 delta", run)
		}
	}
}

func TestTasksUnknownKeyIs404(t *testing.T) {
	s, _, _ := tasksFixture(t)
	cookie, csrf := taskCookie(t, s)

	rec := postDatastar(t, s, cookie, "/ui/tasks/nope/run", url.Values{"csrf": {csrf}})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("run status = %d, want 404", rec.Code)
	}
	rec = getDatastar(t, s, cookie, "/ui/tasks/nope/config")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("config status = %d, want 404", rec.Code)
	}
}

func TestTasksRunNeedsCSRF(t *testing.T) {
	s, _, st := tasksFixture(t)
	cookie, _ := taskCookie(t, s)
	rec := postDatastar(t, s, cookie, "/ui/tasks/checkin/run", url.Values{"csrf": {"wrong"}})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
	runs, err := st.Runs(0)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 0 {
		t.Fatalf("a rejected request still recorded %d runs", len(runs))
	}
}

// ---- settings dialog --------------------------------------------------

func TestTasksConfigDialogIsReadOnly(t *testing.T) {
	s, _, _ := tasksFixture(t)
	cookie := login(t, s)

	rec := getDatastar(t, s, cookie, "/ui/tasks/checkin/config")
	events := assertSSEResponse(t, rec)
	patch := patchFor(t, events, "#task-config-panel")
	if patch.fields["mergeMode"] != "inner" {
		t.Fatalf("merge mode = %q, want inner", patch.fields["mergeMode"])
	}
	frag := patch.fields["fragments"]
	frag = decodeHTML(frag)
	for _, want := range []string{
		`data-on-load="wbShowTaskConfig()"`,
		"每日签到 · 执行设置",
		`id="task-hours"`,
		`id="task-stagger"`,
		"09:00", "21:00",
		"readonly",
		"抖动",
		"执行时间当前由配置文件 tasks.hours 决定，界面编辑未接入。",
		`data-on-click="@post('/ui/tasks/checkin/config'`,
	} {
		if !strings.Contains(frag, want) {
			t.Fatalf("config dialog missing %q", want)
		}
	}
}

func TestTasksConfigSaveStatesReadOnly(t *testing.T) {
	s, _, _ := tasksFixture(t)
	cookie, csrf := taskCookie(t, s)

	rec := postDatastar(t, s, cookie, "/ui/tasks/activity/config", url.Values{"csrf": {csrf}})
	events := assertSSEResponse(t, rec)
	frag := patchFor(t, events, "#task-config-panel").fields["fragments"]
	if !strings.Contains(frag, "执行时间当前由配置文件 tasks.hours 决定，界面编辑未接入。") {
		t.Fatalf("save response does not state the gap: %s", frag)
	}
	if !strings.Contains(frag, "活跃上报 · 执行设置") {
		t.Fatalf("save response is for the wrong task: %s", frag)
	}
}
