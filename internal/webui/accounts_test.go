package webui

import (
	"bytes"
	"fmt"
	"io"
	"mime/multipart"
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
)

// ---- helpers ----------------------------------------------------------

// newAccountsServer builds a server around a caller-supplied pool, so a test
// can drive the clock or stub the account-login service.
func newAccountsServer(t *testing.T, p *pool.Pool, login *accountlogin.Service, authDir string) *Server {
	t.Helper()
	hash, err := config.HashPassword("secret-pw")
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(Options{
		Pool:         p,
		Login:        login,
		AuthDir:      authDir,
		PasswordHash: hash,
		SessionTTL:   time.Hour,
		Secret:       []byte("0123456789abcdef0123456789abcdef"),
	})
	if err != nil {
		t.Fatal(err)
	}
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
		"/ui/accounts/nope/credits",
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
		`name="realm"`,
		`value="global" selected`,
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

func TestAddAccountStepTwoShowsLinkNotFakeQR(t *testing.T) {
	s := newAccountsServer(t, newPool(time.Now), stubLogin(t), t.TempDir())
	cookie := login(t, s)
	sess, _ := s.parseSession(cookie.Value)

	rec := postDatastar(t, s, cookie, "/ui/accounts/new", url.Values{"csrf": {sess.csrf}, "realm": {"cn"}})
	events := assertSSEResponse(t, rec)
	frag := patchFor(t, events, "#add-account-panel").fields["fragments"]
	frag = decodeHTML(frag)
	for _, want := range []string{
		"add-account-step2",
		"二维码未接入",
		"不新增依赖",
		"https://example.test/auth?state=st-1",
		`href="https://example.test/auth?state=st-1"`,
		`data-on-interval__duration.2s="@get('/ui/accounts/new/st-1/status')"`,
		"完成",
	} {
		if !strings.Contains(frag, want) {
			t.Fatalf("step two missing %q", want)
		}
	}
	// No QR bitmap is invented: the step carries no image at all.
	if strings.Contains(frag, "<svg") || strings.Contains(frag, "<img") {
		t.Fatal("step two fabricated a QR image")
	}
	if strings.Contains(frag, "add-account-step1") {
		t.Fatal("step two still contains step one")
	}
}

func TestAddAccountStatusKeepsPolling(t *testing.T) {
	s := newAccountsServer(t, newPool(time.Now), stubLogin(t), t.TempDir())
	cookie := login(t, s)
	sess, _ := s.parseSession(cookie.Value)

	rec := postDatastar(t, s, cookie, "/ui/accounts/new", url.Values{"csrf": {sess.csrf}, "realm": {"cn"}})
	assertSSEResponse(t, rec)

	rec = getDatastar(t, s, cookie, "/ui/accounts/new/st-1/status")
	events := assertSSEResponse(t, rec)
	status := patchFor(t, events, "#add-login-status")
	if status.fields["mergeMode"] != "outer" {
		t.Fatalf("merge mode = %q, want outer", status.fields["mergeMode"])
	}
	frag := status.fields["fragments"]
	if !strings.Contains(frag, "等待浏览器确认…") {
		t.Fatalf("waiting state missing: %s", frag)
	}
	if !strings.Contains(frag, "data-on-interval__duration.2s") {
		t.Fatal("waiting state stopped polling")
	}
}

func TestAddAccountStatusExpired(t *testing.T) {
	s := newAccountsServer(t, newPool(time.Now), stubLogin(t), t.TempDir())
	cookie := login(t, s)

	rec := getDatastar(t, s, cookie, "/ui/accounts/new/gone/status")
	events := assertSSEResponse(t, rec)
	frag := patchFor(t, events, "#add-login-status").fields["fragments"]
	if !strings.Contains(frag, "这次登录已过期") {
		t.Fatalf("expired state missing: %s", frag)
	}
	if strings.Contains(frag, "data-on-interval") {
		t.Fatal("terminal state kept polling")
	}
}
