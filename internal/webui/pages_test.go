package webui

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"git.nite07.com/nite/workbuddy-gateway/internal/auth"
	"git.nite07.com/nite/workbuddy-gateway/internal/config"
	"git.nite07.com/nite/workbuddy-gateway/internal/pool"
	"git.nite07.com/nite/workbuddy-gateway/internal/store"
	"git.nite07.com/nite/workbuddy-gateway/internal/upstream"
)

// ---- helpers ----------------------------------------------------------

// newPageServer builds a server around caller-supplied options. It installs the
// auth fields every test shares, and closes the sampler at cleanup.
func newPageServer(t *testing.T, p *pool.Pool, opts Options) *Server {
	t.Helper()
	hash, err := config.HashPassword("secret-pw")
	if err != nil {
		t.Fatal(err)
	}
	opts.Pool = p
	opts.PasswordHash = hash
	opts.SessionTTL = time.Hour
	opts.Secret = []byte("0123456789abcdef0123456789abcdef")
	if opts.Now == nil {
		opts.Now = time.Now
	}
	s, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// writeAccountFile writes one credential document into an auth directory.
func writeAccountFile(t *testing.T, dir, uid, nickname, realm string) {
	t.Helper()
	doc := fmt.Sprintf("{\"uid\":%q,\"nickname\":%q,\"accessToken\":\"tok-%s\",\"realm\":%q}\n",
		uid, nickname, uid, realm)
	if err := os.WriteFile(filepath.Join(dir, uid+".json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
}

// syncPool loads the auth directory into a fresh pool, which is what the
// production wiring does before the UI starts.
func syncPool(t *testing.T, dir string) *pool.Pool {
	t.Helper()
	accounts, errs := auth.LoadDir(dir)
	if len(errs) > 0 {
		t.Fatalf("auth dir: %v", errs)
	}
	p := pool.New(pool.Options{})
	p.Sync(accounts)
	return p
}

// modelCatalogue renders the enterprise catalogue shape upstream parses: the
// cli agent's model list is the exposed set.
func modelCatalogue(ids ...string) string {
	entries := make([]string, 0, len(ids))
	quoted := make([]string, 0, len(ids))
	for _, id := range ids {
		entries = append(entries, fmt.Sprintf(
			`{"id":%q,"credits":"1.5x","maxInputTokens":128000,"maxOutputTokens":8192,`+
				`"reasoning":{"defaultEffort":"high","supportedEfforts":["low","medium","high"]}}`, id))
		quoted = append(quoted, fmt.Sprintf("%q", id))
	}
	return fmt.Sprintf(`{"code":0,"data":{"models":[%s],"agents":[{"name":"cli","models":[%s]}]}}`,
		strings.Join(entries, ","), strings.Join(quoted, ","))
}

// startModelUpstream serves one catalogue per account. An account absent from
// the map returns 500, which the matrix reports as a per-account failure.
func startModelUpstream(t *testing.T, byUID map[string]string) (*upstream.Client, *int32) {
	t.Helper()
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		// Models calls carry the bearer token but not X-User-Id; the fixture
		// writes tokens as "tok-<uid>".
		uid := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer tok-")
		body, ok := byUID[uid]
		if !ok {
			http.Error(w, "catalogue unavailable", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, ChatBaseGlobal: srv.URL}, &calls
}

// startBillingUpstream answers the credits endpoint with a fixed balance per
// account.
func startBillingUpstream(t *testing.T, balances map[string]int64) *upstream.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		remain, ok := balances[r.Header.Get("X-User-Id")]
		if !ok {
			http.Error(w, "billing unavailable", http.StatusInternalServerError)
			return
		}
		body := fmt.Sprintf(
			`{"code":0,"msg":"ok","data":{"Response":{"Data":{"Accounts":[{"CapacitySize":10000,"CapacityRemain":%d,"CapacityUsed":%d}]}}}}`,
			remain, 10000-remain)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return &upstream.Client{HTTP: srv.Client(), BillingBaseCN: srv.URL, BillingBaseGlobal: srv.URL}
}

// ---- models page ------------------------------------------------------

// modelsFixture builds four accounts: two catalogues overlap, one omits a
// model, one fails, and one of them is disabled in the pool.
func modelsFixture(t *testing.T) (*Server, *pool.Pool) {
	t.Helper()
	dir := t.TempDir()
	writeAccountFile(t, dir, "acc-1", "猫猫头", auth.RealmCN)
	writeAccountFile(t, dir, "acc-2", "work-2", auth.RealmCN)
	writeAccountFile(t, dir, "acc-3", "backup-3", auth.RealmCN)
	writeAccountFile(t, dir, "acc-4", "night-owl", auth.RealmCN)
	p := syncPool(t, dir)
	p.Disable("acc-2", true, "operator")
	up, _ := startModelUpstream(t, map[string]string{
		"acc-1": modelCatalogue("deepseek-v4-flash", "qwen3-max"),
		"acc-2": modelCatalogue("deepseek-v4-flash"),
		"acc-3": modelCatalogue("deepseek-v4-flash"),
		// acc-4 is intentionally absent: its fetch fails.
	})
	return newPageServer(t, p, Options{Upstream: up, AuthDir: dir}), p
}

func TestModelsPageRendersRowsAndAvailability(t *testing.T) {
	s, _ := modelsFixture(t)
	cookie := login(t, s)
	rec := get(t, s, "/ui/models", cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	body = decodeHTML(body)
	for _, want := range []string{
		"<h1>模型</h1>",
		`data-page="models"`,
		`data-bind="q"`,
		"deepseek-v4-flash",
		"qwen3-max",
		"3 / 4 可用",
		"1 / 4 可用",
		"×1.5",
		`data-on-click="@get('/ui/models/avail?model=deepseek-v4-flash')"`,
		// The catalogue metadata must reach the table, not just the matrix.
		`<td class="num" title="上下文窗口 128,000 tokens">128,000</td>`,
		`<td class="num" title="最大输出 8,192 tokens">8,192</td>`,
		`<td class="cell-sub nowrap" title="low · medium · high">low · medium · high</td>`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("models page missing %q", want)
		}
	}
}

func TestModelsPageUsesCacheInsideTTL(t *testing.T) {
	dir := t.TempDir()
	writeAccountFile(t, dir, "acc-1", "猫猫头", auth.RealmCN)
	p := syncPool(t, dir)
	up, calls := startModelUpstream(t, map[string]string{
		"acc-1": modelCatalogue("deepseek-v4-flash"),
	})
	s := newPageServer(t, p, Options{Upstream: up, AuthDir: dir})
	cookie := login(t, s)

	get(t, s, "/ui/models", cookie)
	first := atomic.LoadInt32(calls)
	if first == 0 {
		t.Fatal("first view did not fetch the matrix")
	}
	get(t, s, "/ui/models", cookie)
	second := atomic.LoadInt32(calls)
	if second != first {
		t.Fatalf("second view inside the 60s TTL refetched: %d -> %d", first, second)
	}

	sess, _ := s.parseSession(cookie.Value)
	rec := postDatastar(t, s, cookie, "/ui/models/refresh", url.Values{"csrf": {sess.csrf}})
	events := assertSSEResponse(t, rec)
	patchFor(t, events, "#main")
	if third := atomic.LoadInt32(calls); third <= second {
		t.Fatalf("manual refresh did not bypass cache: %d -> %d", second, third)
	}
}

// TestModelsCacheServesStaleWhileRefreshing proves the expired-cache contract:
// the page gets the old matrix immediately and the single background fetch is
// still in flight. The fake upstream blocks every fetch after the first, so a
// synchronous implementation would hang instead of returning.
func TestModelsCacheServesStaleWhileRefreshing(t *testing.T) {
	release := make(chan struct{})
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) > 1 {
			<-release
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, modelCatalogue("deepseek-v4-flash"))
	}))
	t.Cleanup(srv.Close)
	// The blocking fetch must not keep the cleanup waiting forever if the test
	// fails before it releases the gate.
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})

	p := pool.New(pool.Options{})
	up := &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, ChatBaseGlobal: srv.URL}
	s := newPageServer(t, p, Options{Upstream: up})
	accounts := []upstream.AccountRef{{UID: "acc-1", AccessToken: "tok-acc-1", RealmName: auth.RealmCN}}
	ctx := context.Background()

	if _, err := s.modelMatrix(ctx, accounts); err != nil {
		t.Fatalf("cold matrix: %v", err)
	}
	s.models.mu.Lock()
	s.models.fetched = time.Now().Add(-modelCacheTTL - time.Second)
	s.models.mu.Unlock()

	type result struct {
		res *upstream.ModelMatrixResult
		err error
	}
	done := make(chan result, 1)
	go func() {
		res, err := s.modelMatrix(ctx, accounts)
		done <- result{res: res, err: err}
	}()
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("stale matrix: %v", got.err)
		}
		if got.res == nil || len(got.res.Models) == 0 {
			t.Fatal("stale matrix came back empty")
		}
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("expired cache blocked on the refresh instead of serving stale data")
	}

	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for {
		s.models.mu.Lock()
		refreshed := s.models.inflight == nil && !s.models.fetched.IsZero() &&
			time.Since(s.models.fetched) < time.Minute
		s.models.mu.Unlock()
		if refreshed || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("upstream calls = %d, want 2 (cold + one background refresh)", got)
	}
}

func TestModelsAvailabilityDialogListsBothGroups(t *testing.T) {
	s, _ := modelsFixture(t)
	cookie := login(t, s)
	// Populate the cache the dialog reads.
	get(t, s, "/ui/models", cookie)

	rec := getDatastar(t, s, cookie, "/ui/models/avail?model=qwen3-max")
	events := assertSSEResponse(t, rec)
	patch := patchFor(t, events, "#model-avail-panel")
	if patch.fields["mergeMode"] != "inner" {
		t.Fatalf("merge mode = %q, want inner", patch.fields["mergeMode"])
	}
	frag := patch.fields["fragments"]
	for _, want := range []string{
		`data-on-load="wbShowAvail()"`,
		"可用（1）",
		"不可用（3）",
		"猫猫头",
		`class="tag tag-warn" title="账号已被管理员禁用">work-2（禁用）`,
		`class="tag tag-neutral" title="账号目录里没有这个模型">backup-3（该账号没有此模型）`,
		`class="tag tag-err" title="读取该账号的模型目录失败">night-owl（失败）`,
	} {
		if !strings.Contains(frag, want) {
			t.Fatalf("availability fragment missing %q: %s", want, frag)
		}
	}
	if strings.Contains(frag, "<html") || strings.Contains(frag, "<!doctype") {
		t.Fatal("availability patch contains a whole document")
	}
}

func TestModelsEmptyStates(t *testing.T) {
	// No accounts: the page must say so instead of rendering an empty table.
	s := newPageServer(t, pool.New(pool.Options{}), Options{AuthDir: t.TempDir()})
	cookie := login(t, s)
	body := get(t, s, "/ui/models", cookie).Body.String()
	if !strings.Contains(body, "还没有账号") {
		t.Fatal("missing no-account empty state")
	}

	// Accounts but no upstream client.
	dir := t.TempDir()
	writeAccountFile(t, dir, "acc-1", "猫猫头", auth.RealmCN)
	p := syncPool(t, dir)
	s2 := newPageServer(t, p, Options{AuthDir: dir})
	cookie = login(t, s2)
	body = get(t, s2, "/ui/models", cookie).Body.String()
	if !strings.Contains(body, "上游未配置") {
		t.Fatal("missing upstream-not-configured empty state")
	}
}

// ---- credits page -----------------------------------------------------

// creditsFixture seeds samples and one matching check-in. The timestamps sit
// inside the current local day so the KPI assertions do not depend on when the
// test runs.
func creditsFixture(t *testing.T) (*Server, *pool.Pool, *store.Store, time.Time) {
	t.Helper()
	dir := t.TempDir()
	writeAccountFile(t, dir, "acc-1", "猫猫头", auth.RealmCN)
	writeAccountFile(t, dir, "acc-2", "work-2", auth.RealmCN)
	p := syncPool(t, dir)
	p.SetCredits("acc-1", 9800)
	p.SetCredits("acc-2", 5000)

	now := time.Now()
	day := time.Date(now.Year(), now.Month(), now.Day(), 18, 0, 0, 0, now.Location())
	samples := []store.Sample{
		{At: day.Add(-3 * time.Hour), Account: "acc-1", Credits: 10000},
		{At: day.Add(-2 * time.Hour), Account: "acc-1", Credits: 9000},
		{At: day.Add(-time.Hour), Account: "acc-1", Credits: 9800},
		{At: day.Add(-30 * time.Minute), Account: "acc-2", Credits: 5000},
		{At: day.Add(-20 * time.Minute), Account: "acc-2", Credits: 5200},
	}
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AppendSamples(samples); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendRuns([]store.Run{
		{At: day.Add(-time.Hour), Task: "checkin", Account: "acc-1", OK: true, Delta: 800},
		{At: day.Add(-90 * time.Minute), Task: "activity", Account: "acc-1", OK: true},
	}); err != nil {
		t.Fatal(err)
	}
	s := newPageServer(t, p, Options{
		AuthDir: dir,
		Store:   st,
		Now:     func() time.Time { return day },
	})
	return s, p, st, day
}

func TestCreditsPageRendersLedgerAndDisclaimer(t *testing.T) {
	s, _, _, _ := creditsFixture(t)
	cookie := login(t, s)
	rec := get(t, s, "/ui/credits", cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"<h1>积分</h1>",
		"按余额采样推算，非上游账单",
		"总余额",
		"今日收入",
		"今日支出",
		"14,800",
		"猫猫头",
		"签到",
		"消耗",
		"+800",
		"-1,000",
		"今日签到 1 次",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("credits page missing %q", want)
		}
	}
}

func TestCreditsEmptyStateBeforeSampling(t *testing.T) {
	dir := t.TempDir()
	writeAccountFile(t, dir, "acc-1", "猫猫头", auth.RealmCN)
	p := syncPool(t, dir)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := newPageServer(t, p, Options{AuthDir: dir, Store: st})
	cookie := login(t, s)
	body := get(t, s, "/ui/credits", cookie).Body.String()
	for _, want := range []string{
		"采样尚未开始",
		"采样尚未开始，服务运行后每 5 分钟记录一次。",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("empty credits page missing %q", want)
		}
	}
	if strings.Contains(body, "<tbody>") {
		t.Fatal("empty credits page still rendered a ledger table")
	}
}

func TestCreditsAccountFilterReturnsFragmentOnly(t *testing.T) {
	s, _, _, _ := creditsFixture(t)
	cookie := login(t, s)

	rec := getDatastar(t, s, cookie, "/ui/credits?account=acc-2")
	events := assertSSEResponse(t, rec)
	patch := patchFor(t, events, "#credits-ledger")
	if patch.fields["mergeMode"] != "outer" {
		t.Fatalf("merge mode = %q, want outer", patch.fields["mergeMode"])
	}
	frag := patch.fields["fragments"]
	if !strings.Contains(frag, "work-2") || !strings.Contains(frag, "+200") {
		t.Fatalf("filtered fragment does not show acc-2 rows: %s", frag)
	}
	if strings.Contains(frag, "猫猫头") || strings.Contains(frag, "acc-1") {
		t.Fatalf("filtered fragment leaked acc-1: %s", frag)
	}
	if strings.Contains(frag, "<html") || strings.Contains(frag, "<!doctype") {
		t.Fatal("filtered ledger returned a whole document")
	}

	// A plain GET with the same query still renders the full page, preselected.
	// The dropdown is a Franken <uk-select>, so the selection rides on the host's
	// value attribute and the component shows the matching option text.
	page := get(t, s, "/ui/credits?account=acc-2", cookie).Body.String()
	if !strings.Contains(page, `name="account" value="acc-2"`) {
		t.Fatal("full page did not preselect the filtered account")
	}
	if got := strings.Count(page, `class="cell-main"`); got != 1 {
		t.Fatalf("filtered full page rendered %d ledger rows, want 1", got)
	}
}

func TestBuildLedgerMultipleUnmatchedCheckinsDoesNotPanic(t *testing.T) {
	base := time.Date(2026, 12, 6, 10, 0, 0, 0, time.Local)
	byAccount := map[string][]store.Sample{
		"acc-1": {
			{At: base, Account: "acc-1", Credits: 1000},
			{At: base.Add(30 * time.Minute), Account: "acc-1", Credits: 900},
		},
	}
	runs := []store.Run{
		{At: base.Add(time.Hour), Task: "checkin", Account: "acc-1", OK: true, Delta: 100},
		{At: base.Add(2 * time.Hour), Task: "checkin", Account: "acc-2", OK: true, Delta: 100},
		{At: base.Add(3 * time.Hour), Task: "checkin", Account: "acc-3", OK: true, Delta: 100},
	}
	entries := buildLedger(byAccount, runs, map[string]string{"acc-1": "主号"})
	if len(entries) != 4 {
		t.Fatalf("len(entries) = %d, want 4", len(entries))
	}
}

// ---- sampler ----------------------------------------------------------

func TestSamplerWritesSamplesToStore(t *testing.T) {
	dir := t.TempDir()
	writeAccountFile(t, dir, "acc-1", "猫猫头", auth.RealmCN)
	writeAccountFile(t, dir, "acc-2", "work-2", auth.RealmCN)
	p := syncPool(t, dir)
	up := startBillingUpstream(t, map[string]int64{"acc-1": 600, "acc-2": 900})
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// The sampler starts inside New and takes its first reading immediately.
	s := newPageServer(t, p, Options{
		AuthDir:        dir,
		Store:          st,
		Upstream:       up,
		SampleInterval: time.Hour,
	})

	deadline := time.Now().Add(2 * time.Second)
	var samples []store.Sample
	for {
		samples, err = st.Samples("", time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		if len(samples) >= 2 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(samples) < 2 {
		t.Fatalf("sampler wrote %d samples, want at least 2", len(samples))
	}
	got := map[string]int64{}
	for _, sample := range samples {
		got[sample.Account] = sample.Credits
	}
	if got["acc-1"] != 600 || got["acc-2"] != 900 {
		t.Fatalf("sampled balances = %v, want acc-1=600 acc-2=900", got)
	}
	for _, status := range p.Snapshot() {
		if status.Credits != got[status.UID] {
			t.Fatalf("pool credits for %s = %d, want %d", status.UID, status.Credits, got[status.UID])
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestSamplerSkipsFailingAccount(t *testing.T) {
	dir := t.TempDir()
	writeAccountFile(t, dir, "acc-1", "猫猫头", auth.RealmCN)
	writeAccountFile(t, dir, "acc-2", "work-2", auth.RealmCN)
	p := syncPool(t, dir)
	// acc-2 is not in the map, so its credits call fails.
	up := startBillingUpstream(t, map[string]int64{"acc-1": 700})
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Build without AuthDir so New does not start the loop; this test drives one
	// sampling pass explicitly and asserts exactly what it wrote.
	s := newPageServer(t, p, Options{Store: st, Upstream: up})
	s.opts.AuthDir = dir
	if n := s.sampleOnce(context.Background()); n != 1 {
		t.Fatalf("sampleOnce wrote %d samples, want 1", n)
	}
	samples, err := st.Samples("", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(samples) != 1 || samples[0].Account != "acc-1" || samples[0].Credits != 700 {
		t.Fatalf("samples = %+v, want only acc-1=700", samples)
	}
}

func TestSamplerStopsOnClose(t *testing.T) {
	dir := t.TempDir()
	writeAccountFile(t, dir, "acc-1", "猫猫头", auth.RealmCN)
	p := syncPool(t, dir)
	up := startBillingUpstream(t, map[string]int64{"acc-1": 500})
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := newPageServer(t, p, Options{
		AuthDir:        dir,
		Store:          st,
		Upstream:       up,
		SampleInterval: 25 * time.Millisecond,
	})
	deadline := time.Now().Add(2 * time.Second)
	for {
		samples, err := st.Samples("", time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		if len(samples) >= 2 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := st.Samples("", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(120 * time.Millisecond)
	after, err := st.Samples("", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) {
		t.Fatalf("sampler kept writing after Close: %d -> %d", len(before), len(after))
	}
}
