package httpapi

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"git.nite07.com/nite/workbuddy-gateway/internal/auth"
	"git.nite07.com/nite/workbuddy-gateway/internal/pool"
	"git.nite07.com/nite/workbuddy-gateway/internal/upstream"
)

const sseFrames = `data: {"id":"c1","model":"m","choices":[{"delta":{"role":"assistant","content":""}}]}

data: {"id":"c1","model":"m","choices":[{"delta":{"content":"hello"}}]}

data: {"id":"c1","model":"m","choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1}}

data: [DONE]

`

// TestChatSendsOfficialFingerprintAndAggregates is the fidelity guard: the
// upstream must see the same identity headers the real desktop client sends.
func TestChatSendsOfficialFingerprintAndAggregates(t *testing.T) {
	var seen http.Header
	var seenBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Clone()
		seenBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sseFrames)
	}))
	defer srv.Close()

	up := upstream.New()
	up.ChatBaseCN = srv.URL
	p := pool.New(pool.Options{})
	p.Sync([]*auth.Account{{UID: "acc-1", AccessToken: "tok"}})
	h := NewRouter(Options{APIKey: "k", Pool: p, Upstream: up})

	body := `{"model":"m","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer k")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("response is not JSON: %v (%s)", err, rec.Body.String())
	}
	if len(out.Choices) == 0 || out.Choices[0].Message.Content != "hello" {
		t.Fatalf("aggregated response = %s", rec.Body.String())
	}

	for name, want := range map[string]string{
		"Authorization":       "Bearer tok",
		"X-CodeBuddy-Request": "1",
		"X-Requested-With":    "XMLHttpRequest",
		"Accept-Language":     "zh-CN",
		"Origin":              "https://www.codebuddy.cn",
		"X-Agent-Purpose":     "conversation",
		"X-IDE-Name":          "WorkBuddy",
		"X-Product":           "WorkBuddy",
	} {
		if got := seen.Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if ua := seen.Get("User-Agent"); !strings.HasPrefix(ua, "WorkBuddy/") {
		t.Errorf("User-Agent = %q", ua)
	}
	if len(seen.Get("X-Machine-ID")) != 36 {
		t.Errorf("X-Machine-ID = %q", seen.Get("X-Machine-ID"))
	}
	if seen.Get("X-Conversation-Request-ID") == "" || seen.Get("X-B3-TraceId") == "" {
		t.Error("conversation header family missing")
	}
	// The upstream rejects non-streaming calls, so the body must be rewritten.
	var rewritten map[string]any
	if err := json.Unmarshal(seenBody, &rewritten); err != nil {
		t.Fatalf("upstream body is not JSON: %v", err)
	}
	if rewritten["stream"] != true {
		t.Errorf("stream not forced: %s", seenBody)
	}
	if opts, ok := rewritten["stream_options"].(map[string]any); !ok || opts["include_usage"] != true {
		t.Errorf("stream_options not injected: %s", seenBody)
	}
}

func TestChatRotatesAccountOnRateLimit(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"code":429,"msg":"rate limited"}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sseFrames)
	}))
	defer srv.Close()

	up := upstream.New()
	up.ChatBaseCN = srv.URL
	p := pool.New(pool.Options{BreakerThreshold: 0})
	p.Sync([]*auth.Account{{UID: "a1", AccessToken: "t1"}, {UID: "a2", AccessToken: "t2"}})
	h := NewRouter(Options{APIKey: "k", Pool: p, Upstream: up})

	body := `{"model":"m","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer k")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if calls != 2 {
		t.Fatalf("upstream calls = %d, want 2 (one rate-limited, one success)", calls)
	}
}
