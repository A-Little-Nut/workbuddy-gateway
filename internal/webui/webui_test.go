package webui

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"git.nite07.com/nite/workbuddy-gateway/internal/auth"
	"git.nite07.com/nite/workbuddy-gateway/internal/config"
	"git.nite07.com/nite/workbuddy-gateway/internal/pool"
)

func newServer(t *testing.T) (*Server, *pool.Pool) {
	t.Helper()
	hash, err := config.HashPassword("secret-pw")
	if err != nil {
		t.Fatal(err)
	}
	p := pool.New(pool.Options{})
	p.Sync([]*auth.Account{{UID: "acc-1", Nickname: "Primary"}})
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

func TestAccountsRequiresSession(t *testing.T) {
	s, _ := newServer(t)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ui", nil))
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/ui/signin" {
		t.Fatalf("location = %q", loc)
	}
}

func TestSigninFlowAndDisable(t *testing.T) {
	s, p := newServer(t)

	bad := httptest.NewRecorder()
	form := url.Values{"password": {"wrong"}}
	s.ServeHTTP(bad, httptest.NewRequest(http.MethodPost, "/ui/signin", strings.NewReader(form.Encode())))
	if bad.Code != http.StatusUnauthorized {
		t.Fatalf("wrong password status = %d", bad.Code)
	}

	good := httptest.NewRecorder()
	form = url.Values{"password": {"secret-pw"}}
	req := httptest.NewRequest(http.MethodPost, "/ui/signin", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	s.ServeHTTP(good, req)
	if good.Code != http.StatusSeeOther {
		t.Fatalf("signin status = %d", good.Code)
	}
	cookies := good.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("no session cookie")
	}
	sess, ok := s.parseSession(cookies[0].Value)
	if !ok {
		t.Fatal("session did not verify")
	}

	page := httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/ui", nil)
	req.AddCookie(cookies[0])
	s.ServeHTTP(page, req)
	if page.Code != http.StatusOK {
		t.Fatalf("accounts status = %d", page.Code)
	}
	if !strings.Contains(page.Body.String(), "acc-1") {
		t.Fatal("account row missing from page")
	}

	// Missing CSRF must be rejected.
	noCSRF := httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/ui/accounts/acc-1/disable", strings.NewReader(""))
	req.AddCookie(cookies[0])
	s.ServeHTTP(noCSRF, req)
	if noCSRF.Code != http.StatusForbidden {
		t.Fatalf("missing csrf status = %d, want 403", noCSRF.Code)
	}

	disable := httptest.NewRecorder()
	form = url.Values{"csrf": {sess.csrf}}
	req = httptest.NewRequest(http.MethodPost, "/ui/accounts/acc-1/disable", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookies[0])
	s.ServeHTTP(disable, req)
	if disable.Code != http.StatusSeeOther {
		t.Fatalf("disable status = %d", disable.Code)
	}
	if st := p.Snapshot()[0]; !st.ManualDisabled {
		t.Fatalf("account not disabled: %+v", st)
	}
}

func TestStaticAssetsServed(t *testing.T) {
	s, _ := newServer(t)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ui/static/htmx.min.js", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if rec.Body.Len() == 0 {
		t.Fatal("empty asset")
	}
}
