package webui

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.nite07.com/nite/workbuddy-gateway/internal/config"
	"git.nite07.com/nite/workbuddy-gateway/internal/pool"
)

func TestFirstRunSetupFlow(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	cfg := config.Default()
	cfg.Listen = "127.0.0.1:7863"
	cfg.APIKey = "wb-initialkey123456"
	cfg.UI.Enabled = true
	if err := config.SaveAllowSetup(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}

	p := pool.New(pool.Options{})
	var onSetupCfg config.Config
	s, err := New(Options{
		Pool:       p,
		Config:     cfg,
		ConfigPath: cfgPath,
		SessionTTL: time.Hour,
		Secret:     []byte("0123456789abcdef0123456789abcdef"),
		OnSetup:    func(c config.Config) { onSetupCfg = c },
	})
	if err != nil {
		t.Fatal(err)
	}

	// Root and login redirect to /ui/setup while password_hash is empty.
	for _, target := range []string{"/ui/", "/ui/login", "/ui/overview"} {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/ui/setup" {
			t.Fatalf("GET %s = (%d, %q), want (303, /ui/setup)", target, rec.Code, rec.Header().Get("Location"))
		}
	}

	// Setup page renders pre-filled API key.
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ui/setup", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "wb-initialkey123456") {
		t.Fatalf("GET /ui/setup status=%d missing generated api_key", rec.Code)
	}

	// Mismatched passwords are rejected.
	badForm := url.Values{
		"password":         {"my-secret-pw"},
		"confirm_password": {"other"},
		"api_key":          {"wb-customkey999"},
	}
	badReq := httptest.NewRequest(http.MethodPost, "/ui/setup", strings.NewReader(badForm.Encode()))
	badReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	badRec := httptest.NewRecorder()
	s.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("mismatched password status = %d, want 400", badRec.Code)
	}

	// Valid setup saves config.json, fires OnSetup, sets session cookie, redirects to /ui/overview.
	goodForm := url.Values{
		"password":         {"my-secret-pw"},
		"confirm_password": {"my-secret-pw"},
		"api_key":          {"wb-customkey999"},
	}
	goodReq := httptest.NewRequest(http.MethodPost, "/ui/setup", strings.NewReader(goodForm.Encode()))
	goodReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	goodRec := httptest.NewRecorder()
	s.ServeHTTP(goodRec, goodReq)
	if goodRec.Code != http.StatusSeeOther || goodRec.Header().Get("Location") != "/ui/overview" {
		t.Fatalf("POST /ui/setup = (%d, %q), want (303, /ui/overview)", goodRec.Code, goodRec.Header().Get("Location"))
	}
	if len(goodRec.Result().Cookies()) == 0 {
		t.Fatal("expected session cookie after setup")
	}
	if onSetupCfg.APIKey != "wb-customkey999" {
		t.Fatalf("OnSetup api_key = %q, want wb-customkey999", onSetupCfg.APIKey)
	}
	saved, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("config.Load after setup: %v", err)
	}
	if !config.VerifyPassword(saved.UI.PasswordHash, "my-secret-pw") {
		t.Fatal("saved password hash does not verify")
	}

	// Setup route is locked out once configured.
	lockRec := httptest.NewRecorder()
	s.ServeHTTP(lockRec, httptest.NewRequest(http.MethodGet, "/ui/setup", nil))
	if lockRec.Code != http.StatusSeeOther || lockRec.Header().Get("Location") != "/ui/login" {
		t.Fatalf("GET /ui/setup after completion = (%d, %q), want (303, /ui/login)", lockRec.Code, lockRec.Header().Get("Location"))
	}
}
