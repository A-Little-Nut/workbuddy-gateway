package httpapi

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"git.nite07.com/nite/workbuddy-gateway/internal/auth"
	"git.nite07.com/nite/workbuddy-gateway/internal/pool"
	"git.nite07.com/nite/workbuddy-gateway/internal/store"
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

// sseFramesWithCredit is the shape the upstream really sends: the last frame
// carries usage, and usage carries credit — the per-request charge.
const sseFramesWithCredit = `data: {"id":"c1","model":"m","choices":[{"delta":{"role":"assistant","content":""}}]}

data: {"id":"c1","model":"m","choices":[{"delta":{"content":"hello"}}]}

data: {"id":"c1","model":"m","choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":47,"completion_tokens":169,"total_tokens":216,"credit":0.02,"prompt_cache_hit_tokens":0,"prompt_cache_miss_tokens":47}}

data: [DONE]

`

// TestChatRecordsUsagePerModelAndAccount covers both relay paths: streaming and
// aggregated responses must file the same row. The model recorded is the one the
// client asked for, not the name the upstream echoes back.
func TestChatRecordsUsagePerModelAndAccount(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stream bool
	}{
		{name: "aggregated"},
		{name: "stream", stream: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, sseFramesWithCredit)
			}))
			defer srv.Close()

			up := upstream.New()
			up.ChatBaseCN = srv.URL
			p := pool.New(pool.Options{})
			p.Sync([]*auth.Account{{UID: "acc-1", AccessToken: "tok"}})
			st, err := store.Open(t.TempDir())
			if err != nil {
				t.Fatalf("open store: %v", err)
			}
			h := NewRouter(Options{APIKey: "k", Pool: p, Upstream: up, Usage: st})

			body := `{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}],"stream":` +
				strconv.FormatBool(tc.stream) + `}`
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer k")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
			}

			rows, err := st.UsageRows(store.UsageQuery{ByAccount: true})
			if err != nil {
				t.Fatalf("rows: %v", err)
			}
			if len(rows) != 1 {
				t.Fatalf("rows = %#v, want one model×account row", rows)
			}
			got := rows[0]
			if got.Model != "deepseek-v4.1-flash" || got.Account != "acc-1" {
				t.Fatalf("row key = %q/%q", got.Model, got.Account)
			}
			if got.Requests != 1 || got.CreditSeen != 1 {
				t.Fatalf("requests = %d, credit seen = %d", got.Requests, got.CreditSeen)
			}
			if diff := got.Credit - 0.02; diff > 1e-9 || diff < -1e-9 {
				t.Fatalf("credit = %v, want 0.02", got.Credit)
			}
			if got.PromptTokens != 47 || got.CompletionTokens != 169 || got.CacheMissTokens != 47 {
				t.Fatalf("tokens = %#v", got)
			}
		})
	}
}

// TestChatRecordsUsageWithoutCreditAsUnobserved: sseFrames carries usage but no
// credit field. The request is counted, the charge is left unobserved.
func TestChatRecordsUsageWithoutCreditAsUnobserved(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sseFrames)
	}))
	defer srv.Close()

	up := upstream.New()
	up.ChatBaseCN = srv.URL
	p := pool.New(pool.Options{})
	p.Sync([]*auth.Account{{UID: "acc-1", AccessToken: "tok"}})
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	h := NewRouter(Options{APIKey: "k", Pool: p, Upstream: up, Usage: st})

	body := `{"model":"m","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer k")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}

	rows, err := st.UsageRows(store.UsageQuery{})
	if err != nil {
		t.Fatalf("rows: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %#v", rows)
	}
	if rows[0].Requests != 1 || rows[0].CreditSeen != 0 || rows[0].Credit != 0 {
		t.Fatalf("row = %#v, want one request with no credit observation", rows[0])
	}
}
