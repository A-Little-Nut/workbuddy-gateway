package webui

import (
	"bytes"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.nite07.com/nite/workbuddy-gateway/internal/accountlogin"
	"git.nite07.com/nite/workbuddy-gateway/internal/auth"
	"git.nite07.com/nite/workbuddy-gateway/internal/config"
	"git.nite07.com/nite/workbuddy-gateway/internal/pool"
)

// ---- helpers ----------------------------------------------------------

// newAccountsServer builds a server around a caller-supplied pool, so a test
// can drive the clock or stub the account-login service.
func newAccountsServer(t *testing.T, p *pool.Pool, login *accountlogin.Service, authDir string) *Server {
	t.Helper()
	// A long interval keeps the sign-in poll loop out of tests that only render
	// the dialog; the flow tests pass a short one instead.
	return newAccountsServerFull(t, p, login, authDir, time.Hour)
}

// newAccountsServerFull is newAccountsServer with the sign-in poll interval
// chosen by the caller.
func newAccountsServerFull(t *testing.T, p *pool.Pool, login *accountlogin.Service, authDir string, poll time.Duration) *Server {
	t.Helper()
	return newAccountsServerLogin(t, p, login, authDir, poll, 0)
}

// newAccountsServerLogin also pins the sign-in timeout, so the expiry branch can
// be reached without waiting fifteen minutes.
func newAccountsServerLogin(t *testing.T, p *pool.Pool, login *accountlogin.Service, authDir string, poll, timeout time.Duration) *Server {
	t.Helper()
	hash, err := config.HashPassword("secret-pw")
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(Options{
		Pool:              p,
		Login:             login,
		LoginPollInterval: poll,
		LoginTimeout:      timeout,
		AuthDir:           authDir,
		PasswordHash:      hash,
		SessionTTL:        time.Hour,
		Secret:            []byte("0123456789abcdef0123456789abcdef"),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func newPool(now func() time.Time, accounts ...*auth.Account) *pool.Pool {
	p := pool.New(pool.Options{Now: now})
	p.Sync(accounts)
	return p
}

// getDatastar performs the GET an @get action sends.
func getDatastar(t *testing.T, s *Server, cookie *http.Cookie, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set(datastarRequestHeader, "true")
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

// postDatastar performs the POST an @post action sends. The body is form
// encoded here; the browser sends multipart for the same fields.
func postDatastar(t *testing.T, s *Server, cookie *http.Cookie, path string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set(datastarRequestHeader, "true")
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

type sseEvent struct {
	name   string
	fields map[string]string
}

// parseSSE splits a Datastar response into events. Repeated data fields are
// joined with "\n", which is how the client rebuilds a multi-line fragment.
func parseSSE(t *testing.T, body string) []sseEvent {
	t.Helper()
	var out []sseEvent
	cur := sseEvent{fields: map[string]string{}}
	var data [][2]string
	flush := func() {
		if cur.name == "" && len(data) == 0 {
			return
		}
		joined := map[string][]string{}
		for _, kv := range data {
			joined[kv[0]] = append(joined[kv[0]], kv[1])
		}
		for k, vs := range joined {
			cur.fields[k] = strings.Join(vs, "\n")
		}
		out = append(out, cur)
		cur = sseEvent{fields: map[string]string{}}
		data = nil
	}
	for _, line := range strings.Split(body, "\n") {
		if line == "" {
			flush()
			continue
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		value = strings.TrimPrefix(value, " ")
		switch key {
		case "event":
			cur.name = value
		case "data":
			field, rest, ok := strings.Cut(value, " ")
			if !ok {
				continue
			}
			data = append(data, [2]string{field, rest})
		}
	}
	flush()
	return out
}

// patchFor returns the merge event that targets one selector.
func patchFor(t *testing.T, events []sseEvent, selector string) sseEvent {
	t.Helper()
	for _, e := range events {
		if e.name == "datastar-merge-fragments" && e.fields["selector"] == selector {
			return e
		}
	}
	t.Fatalf("no datastar-merge-fragments event for %s in %+v", selector, events)
	return sseEvent{}
}

// scriptFor returns the script of the first datastar-execute-script event.
func scriptFor(t *testing.T, events []sseEvent) string {
	t.Helper()
	for _, e := range events {
		if e.name == "datastar-execute-script" {
			return e.fields["script"]
		}
	}
	t.Fatalf("no datastar-execute-script event in %+v", events)
	return ""
}

func assertSSEResponse(t *testing.T, rec *httptest.ResponseRecorder) []sseEvent {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content-type = %q, want text/event-stream", ct)
	}
	events := parseSSE(t, rec.Body.String())
	if len(events) == 0 {
		t.Fatal("response carried no events")
	}
	return events
}

// ---- accounts table ---------------------------------------------------

func TestAccountsTableRendersTwoAccounts(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	p := newPool(func() time.Time { return now },
		&auth.Account{UID: "acc-1", Nickname: "猫猫头", RealmName: auth.RealmCN},
		&auth.Account{UID: "acc-2", Nickname: "work-2", RealmName: auth.RealmGlobal},
	)
	p.SetCredits("acc-1", 128400)
	p.SetCredits("acc-2", 64120)
	now = now.Add(24 * time.Hour)
	// A visible drain gives the row a projected runway.
	p.SetCredits("acc-1", 127400)
	p.SetCredits("acc-2", 64120)
	p.Fail("acc-2", 4*time.Minute+12*time.Second, "rate limited")

	s := newAccountsServer(t, p, nil, t.TempDir())
	cookie := login(t, s)
	rec := get(t, s, "/ui/accounts", cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	body = decodeHTML(body)
	for _, want := range []string{
		"<h1>账号</h1>",
		`data-page="accounts"`,
		"猫猫头", "acc-1",
		"work-2", "acc-2",
		"国服", "国际",
		"可用 · 预计 127.4 天耗尽",
		`<span class="uk-badge uk-badge-secondary">冷却中</span>`,
		"4 分 12 秒",
		`显示 <b class="num">2</b> 个账号 · 共 <b class="num">2</b> 个`,
		`data-on-click="@post('/ui/accounts/acc-1/disable'`,
		`data-on-click="@post('/ui/accounts/acc-2/cooldown/clear'`,
		`href="/ui/credits?account=acc-1"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("accounts page missing %q", want)
		}
	}
	if n := strings.Count(body, `class="cell-main"`); n != 2 {
		t.Fatalf("rendered %d account rows, want 2", n)
	}
	if strings.Contains(body, "hx-") {
		t.Fatal("accounts page still contains htmx attributes")
	}
}

func TestAccountsTableShowsDisabledAndRelogin(t *testing.T) {
	p := newPool(time.Now, &auth.Account{UID: "acc-9", Nickname: "backup-3", RealmName: auth.RealmCN})
	p.Disable("acc-9", true, "operator")

	s := newAccountsServer(t, p, nil, t.TempDir())
	cookie := login(t, s)
	body := decodeHTML(get(t, s, "/ui/accounts", cookie).Body.String())
	for _, want := range []string{
		`<span class="uk-badge uk-badge-destructive"`,
		"已禁用",
		`data-on-click="@post('/ui/accounts/acc-9/enable'`,
		`aria-label="重新登录"`,
		`data-on-click="@get('/ui/accounts/new?realm=cn')"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("disabled row missing %q", want)
		}
	}
	if strings.Contains(body, `/ui/accounts/acc-9/disable'`) {
		t.Fatal("disabled row still offers the disable action")
	}
}

// The table shows the stored priority and offers an editable, native number
// control that posts to its own account route.
func TestAccountsTableShowsPriorityControl(t *testing.T) {
	s, p := newServer(t, &auth.Account{UID: "acc-1", Nickname: "Primary"})
	if err := p.SetPriority("acc-1", 7); err != nil {
		t.Fatal(err)
	}
	cookie := login(t, s)
	body := decodeHTML(get(t, s, "/ui/accounts", cookie).Body.String())
	for _, want := range []string{
		">优先级<",
		`name="priority"`,
		`value="7"`,
		`min="0" max="100"`,
		`action="/ui/accounts/acc-1/priority"`,
		`data-on-submit="@post('/ui/accounts/acc-1/priority', {contentType: 'form'})"`,
		`aria-label="保存优先级"`,
		`class="uk-input uk-form-small w-20"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("accounts page missing %q", want)
		}
	}
}

func TestAccountsEmptyState(t *testing.T) {
	s := newAccountsServer(t, newPool(time.Now), nil, t.TempDir())
	cookie := login(t, s)
	rec := get(t, s, "/ui/accounts", cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"还没有账号",
		"用手机扫码，或在浏览器打开授权链接完成登录。",
		`data-on-click="@get('/ui/accounts/new?realm=cn')"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("empty state missing %q", want)
		}
	}
	if strings.Contains(body, "<tbody>") {
		t.Fatal("empty pool still rendered a table")
	}
}

func TestAccountsPageNeedsSession(t *testing.T) {
	s := newAccountsServer(t, newPool(time.Now), nil, t.TempDir())
	rec := get(t, s, "/ui/accounts")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/ui/login" {
		t.Fatalf("location = %q, want /ui/login", loc)
	}
}

func TestAccountsPageLoadsDatastarOnly(t *testing.T) {
	s, _ := newServer(t)
	cookie := login(t, s)
	body := get(t, s, "/ui/accounts", cookie).Body.String()
	if !strings.Contains(body, `type="module" src="/ui/static/datastar.js"`) {
		t.Fatal("shell does not load the Datastar module")
	}
	if strings.Contains(body, "htmx.min.js") {
		t.Fatal("new shell still loads htmx")
	}
}

// ---- row actions ------------------------------------------------------

func TestDisableActionPatchesTable(t *testing.T) {
	s, p := newServer(t)
	cookie := login(t, s)
	sess, ok := s.parseSession(cookie.Value)
	if !ok {
		t.Fatal("session did not verify")
	}

	rec := postDatastar(t, s, cookie, "/ui/accounts/acc-1/disable", url.Values{"csrf": {sess.csrf}})
	events := assertSSEResponse(t, rec)

	table := patchFor(t, events, "#accounts-table")
	if table.fields["mergeMode"] != "outer" {
		t.Fatalf("merge mode = %q, want outer", table.fields["mergeMode"])
	}
	frag := table.fields["fragments"]
	if !strings.Contains(frag, `<div id="accounts-table">`) || !strings.Contains(frag, "已禁用") {
		t.Fatalf("table fragment does not show the new state: %s", frag)
	}
	if strings.Contains(frag, "<html") || strings.Contains(frag, "<!doctype") {
		t.Fatal("table patch contains a whole document")
	}
	alert := patchFor(t, events, "#accounts-alert")
	if strings.Contains(alert.fields["fragments"], "uk-alert") {
		t.Fatalf("success left an alert behind: %s", alert.fields["fragments"])
	}

	st, ok := s.accountStatus("acc-1")
	if !ok || !p.Snapshot()[0].ManualDisabled {
		t.Fatalf("account was not disabled: %+v", st)
	}
}

func TestPriorityActionPatchesTable(t *testing.T) {
	s, p := newServer(t)
	cookie := login(t, s)
	sess, _ := s.parseSession(cookie.Value)

	rec := postDatastar(t, s, cookie, "/ui/accounts/acc-1/priority",
		url.Values{"csrf": {sess.csrf}, "priority": {"9"}})
	events := assertSSEResponse(t, rec)

	table := patchFor(t, events, "#accounts-table")
	if table.fields["mergeMode"] != "outer" {
		t.Fatalf("merge mode = %q, want outer", table.fields["mergeMode"])
	}
	if !strings.Contains(table.fields["fragments"], `value="9"`) {
		t.Fatalf("table fragment does not show the new priority: %s", table.fields["fragments"])
	}
	if got := p.Priority("acc-1"); got != 9 {
		t.Fatalf("pool priority = %d, want 9", got)
	}
	if got, want := scriptFor(t, events), `window.wbToast("优先级已保存。");`; got != want {
		t.Fatalf("success toast = %q, want %q", got, want)
	}
	alert := patchFor(t, events, "#accounts-alert")
	if strings.Contains(alert.fields["fragments"], "uk-alert") {
		t.Fatalf("success left an alert behind: %s", alert.fields["fragments"])
	}
}

// Datastar submits FormData, not a urlencoded body; the priority field has to
// survive that path as well as the CSRF token does.
func TestPriorityActionAcceptsMultipart(t *testing.T) {
	s, p := newServer(t)
	cookie := login(t, s)
	sess, _ := s.parseSession(cookie.Value)

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("csrf", sess.csrf)
	_ = mw.WriteField("priority", "12")
	_ = mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/ui/accounts/acc-1/priority", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set(datastarRequestHeader, "true")
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)

	assertSSEResponse(t, rec)
	if got := p.Priority("acc-1"); got != 12 {
		t.Fatalf("multipart priority = %d, want 12", got)
	}
}

func TestPriorityActionRejectsOutOfRange(t *testing.T) {
	s, p := newServer(t)
	cookie := login(t, s)
	sess, _ := s.parseSession(cookie.Value)

	for _, raw := range []string{"-1", "101", "abc"} {
		rec := postDatastar(t, s, cookie, "/ui/accounts/acc-1/priority",
			url.Values{"csrf": {sess.csrf}, "priority": {raw}})
		events := assertSSEResponse(t, rec)
		alert := patchFor(t, events, "#accounts-alert").fields["fragments"]
		if !strings.Contains(alert, "优先级必须是 0–100 之间的整数。") {
			t.Fatalf("priority %q: alert missing the range message: %s", raw, alert)
		}
		if got := p.Priority("acc-1"); got != 0 {
			t.Fatalf("priority %q was stored as %d", raw, got)
		}
		script := scriptFor(t, events)
		if !strings.Contains(script, "优先级保存失败") || !strings.Contains(script, "0–100") {
			t.Fatalf("priority %q: failure toast is not explicit: %s", raw, script)
		}
	}

	// A rejected value must not reach the state file either. SaveState is the
	// same call the server's periodic writer makes.
	path := filepath.Join(t.TempDir(), "state.json")
	if err := p.SaveState(path); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"priority"`) {
		t.Fatalf("rejected priority was persisted: %s", raw)
	}
}

func TestPriorityActionNeedsCSRF(t *testing.T) {
	s, p := newServer(t)
	cookie := login(t, s)

	rec := postDatastar(t, s, cookie, "/ui/accounts/acc-1/priority",
		url.Values{"priority": {"9"}})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("missing csrf status = %d, want 403", rec.Code)
	}
	if got := p.Priority("acc-1"); got != 0 {
		t.Fatalf("priority changed without a csrf token: %d", got)
	}
}

func TestClearCooldownWithoutCooldownExplains(t *testing.T) {
	s, _ := newServer(t)
	cookie := login(t, s)
	sess, _ := s.parseSession(cookie.Value)

	rec := postDatastar(t, s, cookie, "/ui/accounts/acc-1/cooldown/clear", url.Values{"csrf": {sess.csrf}})
	events := assertSSEResponse(t, rec)
	alert := patchFor(t, events, "#accounts-alert")
	if !strings.Contains(alert.fields["fragments"], "这个账号当前没有冷却。") {
		t.Fatalf("missing explanation in alert fragment: %s", alert.fields["fragments"])
	}
	if !strings.Contains(alert.fields["fragments"], "uk-alert") {
		t.Fatal("alert fragment carries no uk-alert")
	}
}

func TestRefreshAllCreditsWithoutUpstreamExplains(t *testing.T) {
	s, _ := newServer(t)
	cookie := login(t, s)
	sess, _ := s.parseSession(cookie.Value)

	rec := postDatastar(t, s, cookie, "/ui/credits", url.Values{"csrf": {sess.csrf}})
	events := assertSSEResponse(t, rec)
	alert := patchFor(t, events, "#accounts-alert")
	if !strings.Contains(alert.fields["fragments"], "积分刷新未接入") {
		t.Fatalf("missing notice for the disabled refresh: %s", alert.fields["fragments"])
	}
	_ = patchFor(t, events, "#accounts-table")
}

func TestAccountActionNeedsCSRF(t *testing.T) {
	s, p := newServer(t)
	cookie := login(t, s)

	rec := postDatastar(t, s, cookie, "/ui/accounts/acc-1/disable", url.Values{})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("missing csrf status = %d, want 403", rec.Code)
	}
	if p.Snapshot()[0].ManualDisabled {
		t.Fatal("account was disabled without a csrf token")
	}
}

// The browser's Datastar actions submit multipart FormData, which ParseForm
// does not read; the token has to be found through ParseMultipartForm too.
func TestAccountActionAcceptsMultipartCSRF(t *testing.T) {
	s, p := newServer(t)
	cookie := login(t, s)
	sess, _ := s.parseSession(cookie.Value)

	post := func(fields map[string]string) *httptest.ResponseRecorder {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		for k, v := range fields {
			_ = mw.WriteField(k, v)
		}
		_ = mw.Close()
		req := httptest.NewRequest(http.MethodPost, "/ui/accounts/acc-1/disable", &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set(datastarRequestHeader, "true")
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		return rec
	}

	bad := post(map[string]string{"csrf": "wrong"})
	if bad.Code != http.StatusForbidden {
		t.Fatalf("multipart with a wrong token = %d, want 403", bad.Code)
	}
	good := post(map[string]string{"csrf": sess.csrf})
	assertSSEResponse(t, good)
	if !p.Snapshot()[0].ManualDisabled {
		t.Fatal("multipart disable did not land")
	}
}

func TestUnknownAccountIs404(t *testing.T) {
	s, _ := newServer(t)
	cookie := login(t, s)
	sess, _ := s.parseSession(cookie.Value)

	for _, path := range []string{
		"/ui/accounts/nope/disable",
		"/ui/accounts/nope/enable",
		"/ui/accounts/nope/cooldown/clear",
		"/ui/accounts/nope/priority",
		"/ui/accounts/nope/credits",
		"/ui/accounts/nope/delete",
	} {
		rec := postDatastar(t, s, cookie, path, url.Values{"csrf": {sess.csrf}})
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s status = %d, want 404", path, rec.Code)
		}
	}
}

func TestAccountActionWithoutDatastarRedirects(t *testing.T) {
	s, p := newServer(t)
	cookie := login(t, s)
	sess, _ := s.parseSession(cookie.Value)

	form := url.Values{"csrf": {sess.csrf}}
	req := httptest.NewRequest(http.MethodPost, "/ui/accounts/acc-1/disable", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/ui/accounts" {
		t.Fatalf("location = %q, want /ui/accounts", loc)
	}
	if !p.Snapshot()[0].ManualDisabled {
		t.Fatal("disable did not land")
	}
}

// ---- add-account dialog -----------------------------------------------

func TestAddAccountStepOnePreselectsRealm(t *testing.T) {
	s := newAccountsServer(t, newPool(time.Now), nil, t.TempDir())
	cookie := login(t, s)

	rec := getDatastar(t, s, cookie, "/ui/accounts/new?realm=global")
	events := assertSSEResponse(t, rec)
	panel := patchFor(t, events, "#add-account-panel")
	if panel.fields["mergeMode"] != "inner" {
		t.Fatalf("merge mode = %q, want inner", panel.fields["mergeMode"])
	}
	frag := panel.fields["fragments"]
	frag = decodeHTML(frag)
	for _, want := range []string{
		`data-on-load="wbShowAdd()"`,
		`name="realm" value="global"`,
		`<uk-select`,
		`icon="chevron-down"`,
		`name="csrf"`,
		`data-on-submit="@post('/ui/accounts/new'`,
		"开始登录",
	} {
		if !strings.Contains(frag, want) {
			t.Fatalf("step one missing %q", want)
		}
	}
}

func TestAddAccountWithoutServiceExplains(t *testing.T) {
	s := newAccountsServer(t, newPool(time.Now), nil, t.TempDir())
	cookie := login(t, s)
	sess, _ := s.parseSession(cookie.Value)

	rec := postDatastar(t, s, cookie, "/ui/accounts/new", url.Values{"csrf": {sess.csrf}, "realm": {"cn"}})
	events := assertSSEResponse(t, rec)
	frag := patchFor(t, events, "#add-account-panel").fields["fragments"]
	if !strings.Contains(frag, "登录流程未接入") {
		t.Fatalf("missing not-connected notice: %s", frag)
	}
	if !strings.Contains(frag, "add-account-step1") {
		t.Fatal("failure did not stay on step one")
	}
}

// stubLogin returns a service whose upstream answers Start with a fixed state
// and keeps polling pending, which is all the UI needs to render.
func stubLogin(t *testing.T) *accountlogin.Service {
	t.Helper()
	return stubLoginURL(t, "https://example.test/auth?state=st-1")
}

// stubLoginURL is stubLogin with a caller-chosen authorization URL, so a test
// can push a hostile scheme through the dialog.
func stubLoginURL(t *testing.T, authURL string) *accountlogin.Service {
	t.Helper()
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v2/plugin/auth/state":
			_, _ = fmt.Fprintf(w, `{"code":0,"msg":"ok","data":{"state":"st-1","authUrl":%q}}`, authURL)
		case "/v2/plugin/auth/token":
			_, _ = io.WriteString(w, `{"code":1001,"msg":"pending","data":null}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(stub.Close)
	return &accountlogin.Service{BaseURL: map[string]string{auth.RealmCN: stub.URL}}
}

// The authorization link is the only dynamic href in the admin UI. templ
// escapes attribute values but does not inspect the scheme, so the component
// keeps the filter html/template applied: anything that is not http(s),
// mailto, tel or relative renders as a dead link instead of a script URL.
func TestAddAccountStepTwoFiltersHostileAuthURL(t *testing.T) {
	s := newAccountsServer(t, newPool(time.Now), stubLoginURL(t, "javascript:alert(1)"), t.TempDir())
	cookie := login(t, s)
	sess, _ := s.parseSession(cookie.Value)

	rec := postDatastar(t, s, cookie, "/ui/accounts/new", url.Values{"csrf": {sess.csrf}, "realm": {"cn"}})
	events := assertSSEResponse(t, rec)
	frag := patchFor(t, events, "#add-account-panel").fields["fragments"]
	if !strings.Contains(frag, `href="#ZgotmplZ"`) {
		t.Fatalf("hostile auth URL was not filtered: %s", frag)
	}
	if strings.Contains(frag, `href="javascript:`) {
		t.Fatalf("hostile scheme reached the href: %s", frag)
	}
}

// Step two must hand out a scannable code: the phone approves the sign-in, and
// without the QR the operator has no way to complete it from the dialog.
func TestAddAccountStepTwoShowsQRAndLink(t *testing.T) {
	s := newAccountsServer(t, newPool(time.Now), stubLogin(t), t.TempDir())
	cookie := login(t, s)
	sess, _ := s.parseSession(cookie.Value)

	rec := postDatastar(t, s, cookie, "/ui/accounts/new", url.Values{"csrf": {sess.csrf}, "realm": {"cn"}})
	events := assertSSEResponse(t, rec)
	frag := patchFor(t, events, "#add-account-panel").fields["fragments"]
	frag = decodeHTML(frag)
	for _, want := range []string{
		"add-account-step2",
		`<img src="data:image/png;base64,`,
		`alt="授权二维码"`,
		"https://example.test/auth?state=st-1",
		`href="https://example.test/auth?state=st-1"`,
		"在浏览器打开",
		`data-state="pending"`,
		`data-on-load="wbPollLogin()"`,
		`data-on-click="@get('/ui/accounts/new/st-1/status')"`,
		"完成",
	} {
		if !strings.Contains(frag, want) {
			t.Fatalf("step two missing %q", want)
		}
	}
	// Icons come from the uk-icon component; no hand-written SVG may remain.
	if strings.Contains(frag, "<svg") {
		t.Fatal("step two carries a hand-written svg")
	}
	if strings.Contains(frag, "二维码未接入") {
		t.Fatal("step two still claims the QR is missing")
	}
	if strings.Contains(frag, "add-account-step1") {
		t.Fatal("step two still contains step one")
	}
}

func TestAddAccountStatusKeepsPolling(t *testing.T) {
	s := newAccountsServer(t, newPool(time.Now), stubLogin(t), t.TempDir())
	cookie := login(t, s)
	sess, _ := s.parseSession(cookie.Value)

	// Step two arms the client timer once: the trigger and the data-on-load hook
	// live outside #add-login-status, so replacing the status slot on every poll
	// cannot re-arm or disarm it.
	rec := postDatastar(t, s, cookie, "/ui/accounts/new", url.Values{"csrf": {sess.csrf}, "realm": {"cn"}})
	step2 := decodeHTML(patchFor(t, assertSSEResponse(t, rec), "#add-account-panel").fields["fragments"])
	for _, want := range []string{
		`id="add-login-poll"`,
		`data-on-click="@get('/ui/accounts/new/st-1/status')"`,
		`data-on-load="wbPollLogin()"`,
	} {
		if !strings.Contains(step2, want) {
			t.Fatalf("step two lost its poller (%q missing): %s", want, step2)
		}
	}

	rec = getDatastar(t, s, cookie, "/ui/accounts/new/st-1/status")
	events := assertSSEResponse(t, rec)
	status := patchFor(t, events, "#add-login-status")
	if status.fields["mergeMode"] != "outer" {
		t.Fatalf("merge mode = %q, want outer", status.fields["mergeMode"])
	}
	frag := decodeHTML(status.fields["fragments"])
	if !strings.Contains(frag, "等待浏览器确认…") {
		t.Fatalf("waiting state missing: %s", frag)
	}
	if !strings.Contains(frag, `data-state="pending"`) {
		t.Fatalf("waiting state lost its state marker: %s", frag)
	}
	// The swapped slot carries the state and nothing else: a timer inside it
	// would either be re-armed by a patch (the old, fragile design) or lost when
	// a patch failed.
	if strings.Contains(frag, "wbPollLogin") || strings.Contains(frag, "add-login-poll") {
		t.Fatalf("status slot carries the poller, it must not: %s", frag)
	}
	if strings.Contains(frag, "data-on-interval") {
		t.Fatal("waiting state still uses an interval attribute")
	}
}

func TestAddAccountStatusExpired(t *testing.T) {
	s := newAccountsServer(t, newPool(time.Now), stubLogin(t), t.TempDir())
	cookie := login(t, s)

	rec := getDatastar(t, s, cookie, "/ui/accounts/new/gone/status")
	events := assertSSEResponse(t, rec)
	frag := decodeHTML(patchFor(t, events, "#add-login-status").fields["fragments"])
	if !strings.Contains(frag, "这次登录已过期") {
		t.Fatalf("expired state missing: %s", frag)
	}
	if strings.Contains(frag, "wbPollLogin") || strings.Contains(frag, "add-login-poll") {
		t.Fatal("terminal state kept polling")
	}
	// An unknown state is "expired", never "failed": the operator cannot fix a
	// failure they did not cause, only start again.
	if !strings.Contains(frag, `data-state="expired"`) {
		t.Fatalf("unknown state lost its expired marker: %s", frag)
	}
	if strings.Contains(frag, `data-state="failed"`) {
		t.Fatalf("unknown state still renders as a failure: %s", frag)
	}
	if !strings.Contains(frag, "重新开始") {
		t.Fatalf("expired state offers no restart: %s", frag)
	}
}

func TestDeleteAccountRemovesCredentialAndSyncsPool(t *testing.T) {
	authDir := t.TempDir()
	writeAccountFile(t, authDir, "acc-1", "猫猫头", auth.RealmCN)
	writeAccountFile(t, authDir, "acc-2", "work-2", auth.RealmCN)
	p := syncPool(t, authDir)

	changed := 0
	hash, err := config.HashPassword("secret-pw")
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(Options{
		Pool:              p,
		AuthDir:           authDir,
		PasswordHash:      hash,
		SessionTTL:        time.Hour,
		Secret:            []byte("0123456789abcdef0123456789abcdef"),
		OnAccountsChanged: func() { changed++ },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	cookie := login(t, s)
	sess, _ := s.parseSession(cookie.Value)

	rec := postDatastar(t, s, cookie, "/ui/accounts/acc-1/delete", url.Values{"csrf": {sess.csrf}})
	events := assertSSEResponse(t, rec)
	kpis := patchFor(t, events, "#accounts-kpis").fields["fragments"]
	if !strings.Contains(kpis, `data-kpi="accounts">1<`) {
		t.Fatalf("kpis after delete = %s", kpis)
	}
	table := patchFor(t, events, "#accounts-table").fields["fragments"]
	if strings.Contains(table, "acc-1") || !strings.Contains(table, "acc-2") {
		t.Fatalf("table after delete = %s", table)
	}
	if got := scriptFor(t, events); got != `window.wbToast("账号已删除。");` {
		t.Fatalf("delete toast = %q", got)
	}
	if _, err := os.Stat(filepath.Join(authDir, "acc-1.json")); !os.IsNotExist(err) {
		t.Fatalf("credential file still exists: %v", err)
	}
	if p.Len() != 1 {
		t.Fatalf("pool len = %d, want 1", p.Len())
	}
	waitFor(t, time.Second, "OnAccountsChanged callback", func() bool { return changed == 1 })
}
