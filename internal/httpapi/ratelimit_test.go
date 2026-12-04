package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func newLimiterAt(t *testing.T, perMinute int, now *time.Time) *Limiter {
	t.Helper()
	l := NewLimiter(perMinute)
	if l == nil {
		t.Fatalf("NewLimiter(%d) = nil", perMinute)
	}
	l.now = func() time.Time { return *now }
	return l
}

func TestLimiterAllowsThenThrottles(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	l := newLimiterAt(t, 3, &now)

	for i := 0; i < 3; i++ {
		if ok, _ := l.Allow("k"); !ok {
			t.Fatalf("request %d throttled too early", i+1)
		}
	}
	ok, wait := l.Allow("k")
	if ok {
		t.Fatal("fourth request allowed, want throttled")
	}
	if wait <= 0 || wait > 30*time.Second {
		t.Fatalf("wait = %v, want a small positive duration", wait)
	}
}

// The bucket refills at the configured rate, so a client that waits gets
// service again without a restart.
func TestLimiterRefills(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	l := newLimiterAt(t, 60, &now) // one per second

	for i := 0; i < 60; i++ {
		l.Allow("k")
	}
	if ok, _ := l.Allow("k"); ok {
		t.Fatal("allowed past the budget")
	}
	now = now.Add(time.Second)
	if ok, _ := l.Allow("k"); !ok {
		t.Fatal("no token after a second at one per second")
	}
}

// Separate callers have separate budgets.
func TestLimiterIsPerCaller(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	l := newLimiterAt(t, 1, &now)

	if ok, _ := l.Allow("a"); !ok {
		t.Fatal("first caller throttled")
	}
	if ok, _ := l.Allow("a"); ok {
		t.Fatal("first caller not throttled")
	}
	if ok, _ := l.Allow("b"); !ok {
		t.Fatal("second caller inherited the first caller's budget")
	}
}

// A nil limiter is unlimited, which is what a disabled config produces.
func TestNilLimiterAllows(t *testing.T) {
	var l *Limiter
	if ok, _ := l.Allow("k"); !ok {
		t.Fatal("nil limiter throttled")
	}
	if NewLimiter(0) != nil {
		t.Fatal("NewLimiter(0) should be nil")
	}
}

// The middleware answers in the same error envelope as the rest of the
// gateway and sets Retry-After, so a client knows when to come back.
func TestLimiterMiddlewareResponds429(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	l := newLimiterAt(t, 1, &now)

	calls := 0
	h := l.middleware(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req.Header.Set("Authorization", "Bearer k")
	h(httptest.NewRecorder(), req)
	if calls != 1 {
		t.Fatalf("handler calls = %d, want 1", calls)
	}

	rec := httptest.NewRecorder()
	h(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", rec.Code)
	}
	if ra := rec.Header().Get("Retry-After"); ra == "" || ra == "0" {
		t.Fatalf("Retry-After = %q", ra)
	}
	var payload struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode: %v (%s)", err, rec.Body.String())
	}
	if payload.Error.Type != "rate_limit_exceeded" || payload.Error.Message == "" {
		t.Fatalf("payload = %+v", payload)
	}
	if calls != 1 {
		t.Fatalf("handler ran on a throttled request")
	}
}
