package webui

import (
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"git.nite07.com/nite/workbuddy-gateway/internal/accountlogin"
	"git.nite07.com/nite/workbuddy-gateway/internal/auth"
	"git.nite07.com/nite/workbuddy-gateway/internal/config"
	"git.nite07.com/nite/workbuddy-gateway/internal/pool"
	"git.nite07.com/nite/workbuddy-gateway/internal/store"
)

// decodeHTML returns the markup with its entities decoded. templ escapes the
// quotes inside an interpolated attribute value ("&#39;"), which the browser
// decodes again before Datastar reads the attribute; a test that asserts on a
// data-on-* value therefore compares against the decoded form, which is what
// the DOM and the action actually see.
func decodeHTML(s string) string { return html.UnescapeString(s) }

func newServer(t *testing.T, accounts ...*auth.Account) (*Server, *pool.Pool) {
	t.Helper()
	hash, err := config.HashPassword("secret-pw")
	if err != nil {
		t.Fatal(err)
	}
	if len(accounts) == 0 {
		accounts = []*auth.Account{{UID: "acc-1", Nickname: "Primary"}}
	}
	p := pool.New(pool.Options{})
	p.Sync(accounts)
	s, err := New(Options{
		Pool:         p,
		PasswordHash: hash,
		SessionTTL:   time.Hour,
		Secret:       []byte("0123456789abcdef0123456789abcdef"),
	})
	if err != nil {
		t.Fatal(err)
	}
	return s, p
}

// login posts the admin password and returns the session cookie.
func login(t *testing.T, s *Server) *http.Cookie {
	t.Helper()
	form := url.Values{"password": {"secret-pw"}}
	req := httptest.NewRequest(http.MethodPost, "/ui/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("login status = %d, want 303", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/ui/overview" {
		t.Fatalf("login location = %q, want /ui/overview", loc)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("login set no session cookie")
	}
	return cookies[0]
}

// get performs a GET, optionally with the session and extra cookies.
func get(t *testing.T, s *Server, path string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

func TestRootRedirects(t *testing.T) {
	s, _ := newServer(t)

	rec := get(t, s, "/ui/")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("anonymous /ui/ status = %d, want 303", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/ui/login" {
		t.Fatalf("anonymous /ui/ location = %q, want /ui/login", loc)
	}

	rec = get(t, s, "/ui/", login(t, s))
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("signed-in /ui/ status = %d, want 303", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/ui/overview" {
		t.Fatalf("signed-in /ui/ location = %q, want /ui/overview", loc)
	}
}

func TestAccountsViewRequiresSession(t *testing.T) {
	s, _ := newServer(t)
	rec := get(t, s, "/ui/accounts")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/ui/login" {
		t.Fatalf("location = %q, want /ui/login", loc)
	}
}

func TestLoginAndOverviewCounts(t *testing.T) {
	s, p := newServer(t,
		&auth.Account{UID: "acc-1"},
		&auth.Account{UID: "acc-2"},
		&auth.Account{UID: "acc-3"},
	)
	p.SetCredits("acc-1", 100)
	p.SetCredits("acc-2", 200)
	p.SetCredits("acc-3", 300)
	p.Fail("acc-2", time.Hour, "rate limited")
	p.Disable("acc-3", true, "operator")

	cookie := login(t, s)
	rec := get(t, s, "/ui/overview", cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("overview status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`data-kpi="accounts">3<`,
		"可用 1 · 冷却 1 · 禁用 1",
		`data-kpi="credits">600<`,
		`data-kpi="checkin">—<`,
		`data-kpi="requests">—<`,
		"/ui/assets/franken/core.min.css",
		`href="/ui/overview" aria-current="page"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("overview body missing %q", want)
		}
	}
}

func TestViewsRender(t *testing.T) {
	s, _ := newServer(t)
	cookie := login(t, s)
	for name, v := range views {
		rec := get(t, s, "/ui/"+name, cookie)
		if rec.Code != http.StatusOK {
			t.Fatalf("/ui/%s status = %d, want 200", name, rec.Code)
		}
		body := rec.Body.String()
		if !strings.Contains(body, "<h1>"+v.title+"</h1>") {
			t.Fatalf("/ui/%s missing page title %q", name, v.title)
		}
		if !strings.Contains(body, `href="/ui/`+name+`" aria-current="page"`) {
			t.Fatalf("/ui/%s does not highlight its nav item", name)
		}
		// The shell must stay consistent: sidebar, theme toggle, toast host,
		// Datastar for the partial updates the actions send back.
		for _, want := range []string{
			`class="sidebar"`, `id="theme-btn"`, `id="toast-host"`,
			`type="module" src="/ui/static/datastar.js"`,
		} {
			if !strings.Contains(body, want) {
				t.Fatalf("/ui/%s missing %q", name, want)
			}
		}
	}
}

func TestUnknownViewIs404(t *testing.T) {
	s, _ := newServer(t)
	rec := get(t, s, "/ui/nope", login(t, s))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}

func TestFrankenAssets(t *testing.T) {
	s, _ := newServer(t)

	rec := get(t, s, "/ui/assets/franken/core.min.css")
	if rec.Code != http.StatusOK {
		t.Fatalf("css status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/css") {
		t.Fatalf("css content-type = %q, want text/css", ct)
	}
	if rec.Body.Len() == 0 {
		t.Fatal("css body is empty")
	}

	rec = get(t, s, "/ui/assets/franken/icon.iife.js")
	if rec.Code != http.StatusOK {
		t.Fatalf("js status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "javascript") {
		t.Fatalf("js content-type = %q, want javascript", ct)
	}

	if rec = get(t, s, "/ui/assets/franken/missing.css"); rec.Code != http.StatusNotFound {
		t.Fatalf("missing asset status = %d, want 404", rec.Code)
	}

	// Datastar is the only file left under /ui/static. The retired daisyUI and
	// htmx bundles must not be reachable any more.
	rec = get(t, s, "/ui/static/datastar.js")
	if rec.Code != http.StatusOK {
		t.Fatalf("datastar status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "javascript") {
		t.Fatalf("datastar content-type = %q, want javascript", ct)
	}
	for _, gone := range []string{"/ui/static/htmx.min.js", "/ui/static/daisyui.css"} {
		// Without the directory handler these paths fall through to the /ui/
		// catch-all redirect; the point is that they no longer serve a file.
		if rec := get(t, s, gone); rec.Code == http.StatusOK {
			t.Fatalf("%s is still served", gone)
		}
	}
}

func TestThemeCookieIsRenderedServerSide(t *testing.T) {
	s, _ := newServer(t)
	const darkHTML = `<html lang="zh-CN" class="dark">`

	dark := get(t, s, "/ui/login", &http.Cookie{Name: themeCookie, Value: "dark"})
	if !strings.Contains(dark.Body.String(), darkHTML) {
		t.Fatal("dark cookie did not reach the html tag")
	}

	light := get(t, s, "/ui/login", &http.Cookie{Name: themeCookie, Value: "light"})
	if strings.Contains(light.Body.String(), darkHTML) {
		t.Fatal("light cookie still rendered the dark class")
	}

	// No cookie means "follow the system": the server must not decide, and the
	// shell script applies the preference before the first paint.
	system := get(t, s, "/ui/login")
	if strings.Contains(system.Body.String(), darkHTML) {
		t.Fatal("no cookie rendered the dark class")
	}
	if !strings.Contains(system.Body.String(), "prefers-color-scheme: dark") {
		t.Fatal("no-cookie page is missing the system-preference bootstrap")
	}
}

func TestSignout(t *testing.T) {
	s, _ := newServer(t)
	cookie := login(t, s)
	sess, ok := s.parseSession(cookie.Value)
	if !ok {
		t.Fatal("session did not verify")
	}
	form := url.Values{"csrf": {sess.csrf}}
	req := httptest.NewRequest(http.MethodPost, "/ui/logout", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("logout status = %d, want 303", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/ui/login" {
		t.Fatalf("logout location = %q, want /ui/login", loc)
	}
}

func TestWrongPasswordRendersLoginPage(t *testing.T) {
	s, _ := newServer(t)
	form := url.Values{"password": {"wrong"}}
	req := httptest.NewRequest(http.MethodPost, "/ui/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "密码错误。") {
		t.Fatal("error message missing from the login page")
	}
}

// The two fallback pages — a plain browser request to /ui/accounts/new and to a
// pending sign-in — are now templ components. They must keep the wording and
// the form fields of the old daisyUI pages so the add-account flow does not
// regress for a caller that does not send the Datastar header.
func TestFallbackPagesStillRender(t *testing.T) {
	s, _ := newServer(t)
	cookie := login(t, s)

	if rec := get(t, s, "/ui/signin"); rec.Code != http.StatusSeeOther {
		t.Fatalf("legacy signin status = %d, want 303", rec.Code)
	}
	rec := get(t, s, "/ui/accounts/new", cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("add-account status = %d, want 200", rec.Code)
	}
	body := decodeHTML(rec.Body.String())
	for _, want := range []string{
		"<!doctype html>",
		"<h1>Add an account</h1>",
		"Pick the account realm. The next page shows a link to open in the browser.",
		`action="/ui/accounts/new"`,
		`<input type="hidden" name="csrf"`,
		`<option value="cn">CN — codebuddy.cn</option>`,
		`<option value="global">Global — workbuddy.ai</option>`,
		"Start sign-in",
		`href="/ui"`,
		`type="module" src="/ui/static/datastar.js"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("add-account page missing %q", want)
		}
	}

	// A pending sign-in renders the waiting page. Its status slot polls the same
	// URL the old page polled, now through Datastar instead of htmx.
	s.signIns.Begin("state-1", auth.RealmCN, "https://example.test/authorize?code=1")
	rec = get(t, s, "/ui/accounts/new/state-1", cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("login-wait status = %d, want 200", rec.Code)
	}
	body = decodeHTML(rec.Body.String())
	for _, want := range []string{
		"<h1>Finish signing in</h1>",
		"Open this link in a browser and approve the sign-in:",
		`href="https://example.test/authorize?code=1"`,
		`id="add-login-status"`,
		`data-state="pending"`,
		`data-on-load="wbPollLogin()"`,
		`data-on-click="@get('/ui/accounts/new/state-1/status?page=1')"`,
		"waiting for the browser…",
		"Back to accounts",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("login-wait page missing %q", want)
		}
	}

	// The status endpoint answers a non-Datastar caller with the plain fragment,
	// not a document.
	rec = get(t, s, "/ui/accounts/new/unknown/status", cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("status fragment status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Fatalf("status fragment content-type = %q, want text/html", ct)
	}
	if body := decodeHTML(rec.Body.String()); !strings.Contains(body, "这次登录已过期，请重新开始。") {
		t.Fatal("status fragment is missing the expired message")
	}
}

// The fallback page and the add-account dialog poll the same status URL, but
// each gets its own wording back: the page marker picks the component.
func TestLoginStatusFollowsTheCaller(t *testing.T) {
	// The sign-in is already finished, so the added branch needs no login
	// service: the registry holds the terminal answer and renders it.
	s := newAccountsServer(t, newPool(time.Now), nil, t.TempDir())
	cookie := login(t, s)
	s.signIns.Begin("state-2", auth.RealmCN, "https://example.test/a")
	if got := s.signIns.Finish("state-2", accountlogin.Result{UID: "acc-9"}, nil); got.Status != accountlogin.StatusAdded {
		t.Fatalf("seed status = %q, want added (%+v)", got.Status, got)
	}
	poll := func(query string) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/ui/accounts/new/state-2/status"+query, nil)
		req.AddCookie(cookie)
		req.Header.Set(datastarRequestHeader, "true")
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("poll%s status = %d, want 200", query, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
			t.Fatalf("poll%s content-type = %q, want text/event-stream", query, ct)
		}
		return decodeHTML(rec.Body.String())
	}
	if got := poll("?" + statusPageParam + "=1"); !strings.Contains(got, "Account acc-9 added. It joins the pool within a few seconds.") {
		t.Fatalf("fallback poll got the dialog wording:\n%s", got)
	}
	if got := poll(""); !strings.Contains(got, "账号 acc-9 已添加") {
		t.Fatalf("dialog poll got the fallback wording:\n%s", got)
	}
}

func TestDisableActionStillWorks(t *testing.T) {
	s, p := newServer(t)
	cookie := login(t, s)
	sess, ok := s.parseSession(cookie.Value)
	if !ok {
		t.Fatal("session did not verify")
	}

	// Missing CSRF must be rejected.
	req := httptest.NewRequest(http.MethodPost, "/ui/accounts/acc-1/disable", strings.NewReader(""))
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("missing csrf status = %d, want 403", rec.Code)
	}

	form := url.Values{"csrf": {sess.csrf}}
	req = httptest.NewRequest(http.MethodPost, "/ui/accounts/acc-1/disable", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("disable status = %d, want 303", rec.Code)
	}
	if st := p.Snapshot()[0]; !st.ManualDisabled {
		t.Fatalf("account not disabled: %+v", st)
	}
}

func TestOverviewShowsTodayStatsAndAPIAccess(t *testing.T) {
	p := pool.New(pool.Options{})
	p.Sync([]*auth.Account{{UID: "acc-1", Nickname: "Primary"}})

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	today := time.Date(now.Year(), now.Month(), now.Day(), 10, 0, 0, 0, now.Location())
	if err := st.AppendRuns([]store.Run{
		{At: today, Task: "checkin", Account: "acc-1", OK: true, Delta: 800},
		{At: today.Add(time.Minute), Task: "checkin", Account: "acc-2", OK: false, Detail: "failed"},
		{At: today.Add(2 * time.Minute), Task: "activity", Account: "acc-1", OK: true},
		{At: today.AddDate(0, 0, -1), Task: "checkin", Account: "acc-1", OK: true, Delta: 800},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordUsage(store.UsageObservation{
		At: today, Model: "deepseek-v4.1-flash", Account: "acc-1",
		PromptTokens: 100, CompletionTokens: 50, Credit: 0.35, HasCredit: true,
	}); err != nil {
		t.Fatal(err)
	}

	hash, err := config.HashPassword("secret-pw")
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Listen = "127.0.0.1:7863"
	cfg.APIKey = "wb-abcdef1234567890"
	s, err := New(Options{
		Pool:         p,
		Store:        st,
		Config:       cfg,
		PasswordHash: hash,
		SessionTTL:   time.Hour,
		Secret:       []byte("0123456789abcdef0123456789abcdef"),
		Now:          func() time.Time { return today.Add(time.Hour) },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	cookie := login(t, s)
	req := httptest.NewRequest(http.MethodGet, "/ui/overview", nil)
	req.Host = "127.0.0.1:7863"
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("overview status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`data-kpi="checkin">1 / 2<`,
		"成功 1 · 失败 1",
		`data-kpi="requests">1<`,
		"已观测消耗 0.35 积分",
		"API 接入信息",
		"http://127.0.0.1:7863/v1",
		`data-raw="wb-abcdef1234567890"`,
		"wb-a••••••7890",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("overview missing %q", want)
		}
	}
}
