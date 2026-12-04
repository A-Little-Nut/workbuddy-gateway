package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"git.nite07.com/nite/workbuddy-gateway/internal/upstream"
)

func TestCORSAllowsBrowserPreflight(t *testing.T) {
	h := NewRouter(Options{
		APIKey:      "k",
		CORSOrigins: []string{"*"},
		ModelSource: func() []upstream.ModelInfo { return nil },
	})

	req := httptest.NewRequest(http.MethodOptions, "/v1/models", nil)
	req.Header.Set("Origin", "https://chat.example.com")
	req.Header.Set("Access-Control-Request-Method", "GET")
	req.Header.Set("Access-Control-Request-Headers", "authorization")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("preflight status = %d, want 204", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://chat.example.com" {
		t.Fatalf("allow-origin = %q", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Headers"); got == "" {
		t.Fatal("allow-headers missing: the browser cannot send Authorization")
	}
}

func TestCORSDisabledWhenUnset(t *testing.T) {
	h := NewRouter(Options{APIKey: "k", ModelSource: func() []upstream.ModelInfo { return nil }})
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Origin", "https://chat.example.com")
	req.Header.Set("Authorization", "Bearer k")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("allow-origin = %q, want empty", got)
	}
}
