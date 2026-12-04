package webui

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"git.nite07.com/nite/workbuddy-gateway/internal/accountlogin"
	"git.nite07.com/nite/workbuddy-gateway/internal/auth"
	"git.nite07.com/nite/workbuddy-gateway/internal/pool"
)

// fakeUpstream is the account service the sign-in flow talks to: it hands out a
// state and an authorisation URL, answers "still pending" until the test says
// the browser approved the sign-in, and then returns a token plus the account
// document. It also insists on the session cookie it set at Start, which is what
// makes the shared cookie jar observable.
type fakeUpstream struct {
	*httptest.Server

	mu         sync.Mutex
	authorized bool
	sawCookie  bool
	polls      int
	starts     int
	failStatus int
}

// fakeState is the state every sign-in in these tests polls with.
const fakeState = "st-e2e-1234567890"

// fakeUID is the uid the fake account endpoint reports.
const fakeUID = "uid-e2e-1"

func newFakeUpstream(t *testing.T) *fakeUpstream {
	t.Helper()
	up := &fakeUpstream{}
	up.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v2/plugin/auth/state":
			if r.Method != http.MethodPost {
				http.Error(w, "method", http.StatusMethodNotAllowed)
				return
			}
			up.mu.Lock()
			up.starts++
			up.mu.Unlock()
			// The browser session is bound to this cookie; a client without a
			// cookie jar cannot complete the flow.
			http.SetCookie(w, &http.Cookie{Name: "upstream_session", Value: "abc123", Path: "/"})
			fmt.Fprintf(w, `{"code":0,"msg":"ok","data":{"state":%q,"authUrl":"http://example.test/authorize?state=%s"}}`, fakeState, fakeState)
		case "/v2/plugin/auth/token":
			up.mu.Lock()
			failStatus := up.failStatus
			up.mu.Unlock()
			if failStatus != 0 {
				http.Error(w, `{"code":5000,"msg":"upstream down"}`, failStatus)
				return
			}
			if r.URL.Query().Get("state") != fakeState {
				_, _ = w.Write([]byte(`{"code":1002,"msg":"unknown state","data":null}`))
				return
			}
			c, err := r.Cookie("upstream_session")
			if err != nil || c.Value != "abc123" {
				// A stateless client never gets past this: it is the cookie the
				// Start call handed out.
				_, _ = w.Write([]byte(`{"code":1002,"msg":"session cookie missing","data":null}`))
				return
			}
			up.mu.Lock()
			up.sawCookie = true
			up.mu.Unlock()
			up.mu.Lock()
			up.polls++
			authorized := up.authorized
			up.mu.Unlock()
			if !authorized {
				_, _ = w.Write([]byte(`{"code":1001,"msg":"login ing","data":null}`))
				return
			}
			_, _ = w.Write([]byte(`{"code":0,"msg":"ok","data":{"accessToken":"tok-e2e","refreshToken":"ref-e2e","expiresIn":3600,"domain":"codebuddy.cn"}}`))
		case "/v2/plugin/login/account":
			if r.Header.Get("Authorization") != "Bearer tok-e2e" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			fmt.Fprintf(w, `{"code":0,"msg":"ok","data":{"uid":%q,"enterpriseId":"ent-e2e","nickname":"E2E 账号"}}`, fakeUID)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(up.Close)
	return up
}

// service is the accountlogin.Service pointed at this fake.
func (u *fakeUpstream) service() *accountlogin.Service {
	return &accountlogin.Service{BaseURL: map[string]string{auth.RealmCN: u.URL, auth.RealmGlobal: u.URL}}
}

// authorize simulates the operator approving the sign-in in the browser.
func (u *fakeUpstream) authorize() {
	u.mu.Lock()
	u.authorized = true
	u.mu.Unlock()
}

// failToken makes the token endpoint answer with a hard HTTP error, which is
// the "the call itself broke" branch.
func (u *fakeUpstream) failToken(status int) {
	u.mu.Lock()
	u.failStatus = status
	u.mu.Unlock()
}

func (u *fakeUpstream) startCount() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.starts
}

func (u *fakeUpstream) pollCount() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.polls
}

func (u *fakeUpstream) cookieSeen() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.sawCookie
}

// newFlowServer builds a server whose sign-in poll loop runs fast enough for a
// test to observe it.
func newFlowServer(t *testing.T, up *fakeUpstream, authDir string) (*Server, *pool.Pool) {
	t.Helper()
	p := newPool(time.Now)
	s := newAccountsServerFull(t, p, up.service(), authDir, 5*time.Millisecond)
	return s, p
}

// waitFor polls cond until it holds or the deadline passes.
func waitFor(t *testing.T, deadline time.Duration, what string, cond func() bool) {
	t.Helper()
	limit := time.Now().Add(deadline)
	for time.Now().Before(limit) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// TestSignInFlowSavesAccountWithoutClientPolling is the regression test for the
// reported defect: the dialog showed step two, the browser finished the sign-in,
// and nothing landed in auths/.
//
// The cause was that the step-two fragment asked Datastar for a repeating
// data-on-interval action the vendored Datastar does not implement, so the
// status endpoint was never called, Poll never ran and Save never happened. The
// flow now runs on the server, and this test never touches the status endpoint
// before asserting the credential is on disk: it must not depend on any browser
// request.
func TestSignInFlowSavesAccountWithoutClientPolling(t *testing.T) {
	up := newFakeUpstream(t)
	dir := t.TempDir()
	s, p := newFlowServer(t, up, dir)
	cookie := login(t, s)
	sess, _ := s.parseSession(cookie.Value)

	rec := postDatastar(t, s, cookie, "/ui/accounts/new", url.Values{"csrf": {sess.csrf}, "realm": {"cn"}})
	events := assertSSEResponse(t, rec)
	frag := decodeHTML(patchFor(t, events, "#add-account-panel").fields["fragments"])
	// Step two must carry a real bitmap of the auth URL, not a placeholder.
	if !strings.Contains(frag, `<img src="data:image/png;base64,`) {
		t.Fatalf("step two rendered no QR image: %s", frag)
	}

	// Nothing polls the UI endpoint here; the browser approving the sign-in is
	// the only event, exactly like the operator scanning the QR code.
	up.authorize()

	file := filepath.Join(dir, fakeUID+".json")
	waitFor(t, 3*time.Second, "credential file", func() bool {
		_, err := os.Stat(file)
		return err == nil
	})

	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("read credential: %v", err)
	}
	var saved struct {
		Account struct {
			UID      string `json:"uid"`
			Nickname string `json:"nickname"`
		} `json:"account"`
		Auth struct {
			AccessToken  string `json:"accessToken"`
			RefreshToken string `json:"refreshToken"`
			Realm        string `json:"realm"`
			ExpiresAt    int64  `json:"expiresAt"`
		} `json:"auth"`
	}
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatalf("credential is not the expected document: %v\n%s", err, raw)
	}
	if saved.Account.UID != fakeUID || saved.Auth.AccessToken != "tok-e2e" || saved.Auth.RefreshToken != "ref-e2e" {
		t.Fatalf("credential content wrong: %+v", saved)
	}
	if saved.Auth.Realm != auth.RealmCN {
		t.Fatalf("credential realm = %q, want %q", saved.Auth.Realm, auth.RealmCN)
	}
	if saved.Auth.ExpiresAt == 0 {
		t.Fatal("credential has no expiresAt")
	}

	// The pool must show the account right away, not a watcher tick later.
	waitFor(t, 2*time.Second, "pool to hold the account", func() bool {
		for _, row := range p.Snapshot() {
			if row.UID == fakeUID {
				return true
			}
		}
		return false
	})

	// The fake refuses the token call without the cookie its Start handed out,
	// so a completed flow proves Start/Poll share one jar.
	if !up.cookieSeen() {
		t.Fatal("token call did not replay the sign-in cookie: Start and Poll share no jar")
	}
	if up.pollCount() == 0 {
		t.Fatal("upstream was never polled")
	}
}

// TestSignInStatusReportsAddedAndPatchesTable covers what the dialog shows after
// a completed sign-in: the status fragment turns terminal and the table patch
// already contains the new row.
func TestSignInStatusReportsAddedAndPatchesTable(t *testing.T) {
	up := newFakeUpstream(t)
	dir := t.TempDir()
	s, _ := newFlowServer(t, up, dir)
	cookie := login(t, s)
	sess, _ := s.parseSession(cookie.Value)

	rec := postDatastar(t, s, cookie, "/ui/accounts/new", url.Values{"csrf": {sess.csrf}, "realm": {"cn"}})
	assertSSEResponse(t, rec)

	// While the browser has not approved anything the status stays pending and
	// keeps its poll trigger armed.
	rec = getDatastar(t, s, cookie, "/ui/accounts/new/"+fakeState+"/status")
	frag := decodeHTML(patchFor(t, assertSSEResponse(t, rec), "#add-login-status").fields["fragments"])
	if !strings.Contains(frag, `data-state="pending"`) {
		t.Fatalf("pending status lost its state marker: %s", frag)
	}
	if strings.Contains(frag, "add-login-poll") || strings.Contains(frag, "wbPollLogin") {
		t.Fatalf("pending status carries the poller, which lives in step two: %s", frag)
	}

	up.authorize()
	waitFor(t, 3*time.Second, "status to report added", func() bool {
		rec := getDatastar(t, s, cookie, "/ui/accounts/new/"+fakeState+"/status")
		return strings.Contains(rec.Body.String(), "added")
	})

	rec = getDatastar(t, s, cookie, "/ui/accounts/new/"+fakeState+"/status")
	events := assertSSEResponse(t, rec)
	status := decodeHTML(patchFor(t, events, "#add-login-status").fields["fragments"])
	if !strings.Contains(status, `data-state="added"`) {
		t.Fatalf("terminal status is not marked added: %s", status)
	}
	if !strings.Contains(status, fakeUID) {
		t.Fatalf("terminal status does not name the account: %s", status)
	}
	if strings.Contains(status, "add-login-poll") || strings.Contains(status, "wbPollLogin") {
		t.Fatal("terminal status kept polling")
	}
	// The dialog closes itself: the operator never clicks "完成" to see a
	// sign-in that already succeeded.
	if !strings.Contains(status, `data-on-load="wbLoginDone()"`) {
		t.Fatalf("added status does not close the dialog: %s", status)
	}
	table := patchFor(t, events, "#accounts-table").fields["fragments"]
	if !strings.Contains(table, fakeUID) {
		t.Fatalf("table patch does not carry the new account: %s", table)
	}
	kpis := patchFor(t, events, "#accounts-kpis").fields["fragments"]
	if !strings.Contains(kpis, `data-kpi="accounts"`) || !strings.Contains(kpis, ">1<") {
		t.Fatalf("KPI patch does not count the new account: %s", kpis)
	}
}

// TestSignInStatusSurvivesRestartOfPollingPath checks the expired-state path the
// dialog shows when its state is unknown (server restart, stale tab).
func TestSignInStatusExpiredPath(t *testing.T) {
	up := newFakeUpstream(t)
	s, _ := newFlowServer(t, up, t.TempDir())
	cookie := login(t, s)

	rec := getDatastar(t, s, cookie, "/ui/accounts/new/nope/status")
	frag := decodeHTML(patchFor(t, assertSSEResponse(t, rec), "#add-login-status").fields["fragments"])
	if !strings.Contains(frag, "这次登录已过期") || !strings.Contains(frag, `data-state="expired"`) {
		t.Fatalf("unknown state did not render the expired status: %s", frag)
	}
	if strings.Contains(frag, `data-state="failed"`) {
		t.Fatalf("unknown state still renders as a login failure: %s", frag)
	}
}

// TestSignInStatusStaysAddedUnderConcurrentPolls is the two-tabs case at the
// HTTP layer: ten simultaneous reads of a finished state all get the same
// answer, and the credential file is not rewritten (a second Save would move the
// atomic rename to a new inode).
func TestSignInStatusStaysAddedUnderConcurrentPolls(t *testing.T) {
	up := newFakeUpstream(t)
	dir := t.TempDir()
	s, _ := newFlowServer(t, up, dir)
	cookie := login(t, s)
	sess, _ := s.parseSession(cookie.Value)

	rec := postDatastar(t, s, cookie, "/ui/accounts/new", url.Values{"csrf": {sess.csrf}, "realm": {"cn"}})
	assertSSEResponse(t, rec)
	up.authorize()
	waitFor(t, 3*time.Second, "status to report added", func() bool {
		rec := getDatastar(t, s, cookie, "/ui/accounts/new/"+fakeState+"/status")
		return strings.Contains(rec.Body.String(), `data-state="added"`)
	})

	file := filepath.Join(dir, fakeUID+".json")
	before := fileInode(t, file)

	const readers = 10
	bodies := make([]string, readers)
	var wg sync.WaitGroup
	for i := 0; i < readers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, "/ui/accounts/new/"+fakeState+"/status", nil)
			req.Header.Set(datastarRequestHeader, "true")
			req.AddCookie(cookie)
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, req)
			bodies[i] = rec.Body.String()
		}(i)
	}
	wg.Wait()

	for i, body := range bodies {
		if !strings.Contains(body, `data-state="added"`) || !strings.Contains(body, fakeUID) {
			t.Fatalf("reader %d did not get the added answer:\n%s", i, body)
		}
	}
	if after := fileInode(t, file); after != before {
		t.Fatalf("credential file was rewritten by a status read (inode %d then %d)", before, after)
	}

	// The terminal answer also survives later reads, so a tab that comes back
	// after a minute still sees the same thing.
	for i := 0; i < 3; i++ {
		rec := getDatastar(t, s, cookie, "/ui/accounts/new/"+fakeState+"/status")
		if body := rec.Body.String(); !strings.Contains(body, `data-state="added"`) {
			t.Fatalf("repeat read %d lost the terminal answer:\n%s", i, body)
		}
	}
}

// TestSignInTwoTabsSavesOnce covers the duplicate-submit defect: the dialog
// posted twice (two tabs, a double click), upstream handed out the same state
// both times, and the operator must still end up with exactly one account and
// one credential file.
func TestSignInTwoTabsSavesOnce(t *testing.T) {
	up := newFakeUpstream(t)
	dir := t.TempDir()
	s, _ := newFlowServer(t, up, dir)
	cookie := login(t, s)
	sess, _ := s.parseSession(cookie.Value)

	for i := 0; i < 2; i++ {
		rec := postDatastar(t, s, cookie, "/ui/accounts/new", url.Values{"csrf": {sess.csrf}, "realm": {"cn"}})
		frag := decodeHTML(patchFor(t, assertSSEResponse(t, rec), "#add-account-panel").fields["fragments"])
		if !strings.Contains(frag, "add-account-step2") {
			t.Fatalf("submit %d did not render step two: %s", i, frag)
		}
	}
	up.authorize()
	waitFor(t, 3*time.Second, "status to report added", func() bool {
		rec := getDatastar(t, s, cookie, "/ui/accounts/new/"+fakeState+"/status")
		return strings.Contains(rec.Body.String(), `data-state="added"`)
	})

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != fakeUID+".json" {
		t.Fatalf("auth dir holds %d files, want only one credential: %v", len(entries), entries)
	}
	if n := up.startCount(); n != 2 {
		t.Fatalf("upstream saw %d state calls, want 2 (one per tab)", n)
	}
}

// TestSignInResumeDoesNotRestart: a POST that names an existing state resumes
// that sign-in instead of asking upstream for a second one, so a retried submit
// cannot leave an orphaned poll loop behind.
func TestSignInResumeDoesNotRestart(t *testing.T) {
	up := newFakeUpstream(t)
	s, _ := newFlowServer(t, up, t.TempDir())
	cookie := login(t, s)
	sess, _ := s.parseSession(cookie.Value)

	rec := postDatastar(t, s, cookie, "/ui/accounts/new", url.Values{"csrf": {sess.csrf}, "realm": {"cn"}})
	assertSSEResponse(t, rec)
	first := up.startCount()

	rec = postDatastar(t, s, cookie, "/ui/accounts/new",
		url.Values{"csrf": {sess.csrf}, "realm": {"cn"}, "state": {fakeState}})
	frag := decodeHTML(patchFor(t, assertSSEResponse(t, rec), "#add-account-panel").fields["fragments"])
	if !strings.Contains(frag, "add-account-step2") {
		t.Fatalf("resume did not render step two: %s", frag)
	}
	if !strings.Contains(frag, fakeState) {
		t.Fatalf("resume rendered a different state: %s", frag)
	}
	if got := up.startCount(); got != first {
		t.Fatalf("resume called upstream Start again (%d then %d)", first, got)
	}
}

// TestSignInFailedStatusCarriesReason covers the failure branch the dialog
// renders: the upstream breaks for good, the state turns failed, the reason is
// shown and a restart is offered.
func TestSignInFailedStatusCarriesReason(t *testing.T) {
	up := newFakeUpstream(t)
	up.failToken(http.StatusBadGateway)
	s, _ := newFlowServer(t, up, t.TempDir())
	cookie := login(t, s)
	sess, _ := s.parseSession(cookie.Value)

	rec := postDatastar(t, s, cookie, "/ui/accounts/new", url.Values{"csrf": {sess.csrf}, "realm": {"cn"}})
	assertSSEResponse(t, rec)

	waitFor(t, 3*time.Second, "status to report failed", func() bool {
		rec := getDatastar(t, s, cookie, "/ui/accounts/new/"+fakeState+"/status")
		return strings.Contains(rec.Body.String(), `data-state="failed"`)
	})
	rec = getDatastar(t, s, cookie, "/ui/accounts/new/"+fakeState+"/status")
	frag := decodeHTML(patchFor(t, assertSSEResponse(t, rec), "#add-login-status").fields["fragments"])
	if !strings.Contains(frag, "登录失败") {
		t.Fatalf("failed state missing its title: %s", frag)
	}
	if !strings.Contains(frag, "502") {
		t.Fatalf("failed state lost the upstream reason: %s", frag)
	}
	if !strings.Contains(frag, "重新开始") {
		t.Fatalf("failed state offers no restart: %s", frag)
	}
	if strings.Contains(frag, "add-login-poll") || strings.Contains(frag, "wbPollLogin") {
		t.Fatalf("failed state kept polling: %s", frag)
	}
}

// fileInode identifies a file's content generation: accountlogin.Save writes
// through an atomic rename, so a second write lands on a different inode.
func fileInode(t *testing.T, path string) uint64 {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("stat %s: no syscall.Stat_t", path)
	}
	return st.Ino
}

// TestSignInTimeoutRendersExpired drives the expiry branch over HTTP: nobody
// approves the sign-in before the deadline, the server gives up, and the page
// says "expired, start again" instead of waiting forever or claiming failure.
func TestSignInTimeoutRendersExpired(t *testing.T) {
	up := newFakeUpstream(t)
	p := newPool(time.Now)
	s := newAccountsServerLogin(t, p, up.service(), t.TempDir(), 5*time.Millisecond, 40*time.Millisecond)
	cookie := login(t, s)
	sess, _ := s.parseSession(cookie.Value)

	rec := postDatastar(t, s, cookie, "/ui/accounts/new", url.Values{"csrf": {sess.csrf}, "realm": {"cn"}})
	assertSSEResponse(t, rec)

	waitFor(t, 3*time.Second, "status to report expired", func() bool {
		rec := getDatastar(t, s, cookie, "/ui/accounts/new/"+fakeState+"/status")
		return strings.Contains(rec.Body.String(), `data-state="expired"`)
	})
	rec = getDatastar(t, s, cookie, "/ui/accounts/new/"+fakeState+"/status")
	frag := decodeHTML(patchFor(t, assertSSEResponse(t, rec), "#add-login-status").fields["fragments"])
	if !strings.Contains(frag, "这次登录已过期") || !strings.Contains(frag, "重新开始") {
		t.Fatalf("expired status lacks its wording or restart: %s", frag)
	}
	if strings.Contains(frag, "add-login-poll") || strings.Contains(frag, "wbPollLogin") {
		t.Fatalf("expired status kept polling: %s", frag)
	}
	// Expired is terminal: a second read answers the same thing.
	again := getDatastar(t, s, cookie, "/ui/accounts/new/"+fakeState+"/status")
	if !strings.Contains(again.Body.String(), `data-state="expired"`) {
		t.Fatalf("repeat read changed the expired answer:\n%s", again.Body.String())
	}
}
