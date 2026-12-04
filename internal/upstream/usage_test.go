package upstream

import (
	"bytes"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestUsageObserveKeepsEarlierFields pins the merge rule: the last usage frame
// wins, but a frame that omits a field does not erase the value an earlier
// frame reported.
func TestUsageObserveKeepsEarlierFields(t *testing.T) {
	var u Usage
	if u.Observed {
		t.Fatal("zero Usage claims an observation")
	}
	u.Observe(map[string]any{
		"prompt_tokens":            float64(47),
		"completion_tokens":        float64(169),
		"prompt_cache_hit_tokens":  float64(0),
		"prompt_cache_miss_tokens": float64(47),
	})
	u.Observe(map[string]any{"credit": 0.02})
	u.Observe(map[string]any{"total_tokens": float64(216)})

	if !u.Observed {
		t.Fatal("Observed = false after a usage object")
	}
	if u.PromptTokens != 47 || u.CompletionTokens != 169 {
		t.Errorf("tokens = %d/%d, want 47/169", u.PromptTokens, u.CompletionTokens)
	}
	if u.CacheMissTokens != 47 || u.CacheHitTokens != 0 {
		t.Errorf("cache = %d hit / %d miss", u.CacheHitTokens, u.CacheMissTokens)
	}
	if !u.HasCredit || u.Credit != 0.02 {
		t.Errorf("credit = %v (has=%v), want 0.02", u.Credit, u.HasCredit)
	}
}

// TestUsageObserveDistinguishesMissingCreditFromZero is the accounting edge the
// whole feature rests on: an absent field is an unobserved charge, an explicit
// zero is a free request.
func TestUsageObserveDistinguishesMissingCreditFromZero(t *testing.T) {
	var missing Usage
	missing.Observe(map[string]any{"prompt_tokens": float64(5)})
	if missing.HasCredit {
		t.Fatal("usage without a credit field reported a credit observation")
	}
	if missing.Credit != 0 {
		t.Fatalf("credit = %v, want 0", missing.Credit)
	}

	var free Usage
	free.Observe(map[string]any{"prompt_tokens": float64(5), "credit": float64(0)})
	if !free.HasCredit || free.Credit != 0 {
		t.Fatalf("explicit zero = (%v,%v), want (0,true)", free.Credit, free.HasCredit)
	}
}

func TestUsageFromResponse(t *testing.T) {
	u, ok := UsageFromResponse(map[string]any{
		"usage": map[string]any{"prompt_tokens": float64(3), "completion_tokens": float64(1), "credit": 0.03},
	})
	if !ok || !u.Observed {
		t.Fatalf("ok = %v observed = %v", ok, u.Observed)
	}
	if u.PromptTokens != 3 || u.CompletionTokens != 1 || !u.HasCredit || u.Credit != 0.03 {
		t.Fatalf("usage = %#v", u)
	}

	if _, ok := UsageFromResponse(map[string]any{"usage": nil}); ok {
		t.Fatal("null usage counted as an observation")
	}
	if _, ok := UsageFromResponse(map[string]any{}); ok {
		t.Fatal("a response without usage counted as an observation")
	}
}

const usageStream = `data: {"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"}}],"usage":null}

data: {"id":"c1","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":47,"completion_tokens":169,"total_tokens":216,"credit":0.02,"prompt_cache_hit_tokens":0,"prompt_cache_miss_tokens":47}}

data: [DONE]

`

// TestStreamObservedReportsUsage proves two things at once: the observer sees
// the usage the upstream declared, and the client's bytes are byte-identical to
// the plain relay.
func TestStreamObservedReportsUsage(t *testing.T) {
	plain := httptest.NewRecorder()
	if err := Stream(plain, strings.NewReader(usageStream)); err != nil {
		t.Fatalf("stream: %v", err)
	}

	observed := httptest.NewRecorder()
	var calls int
	var got Usage
	err := StreamObserved(observed, strings.NewReader(usageStream), func(u Usage) {
		calls++
		got = u
	})
	if err != nil {
		t.Fatalf("stream observed: %v", err)
	}
	if calls != 1 {
		t.Fatalf("observer called %d times, want 1", calls)
	}
	if !got.Observed || !got.HasCredit || got.Credit != 0.02 {
		t.Fatalf("observed usage = %#v", got)
	}
	if got.PromptTokens != 47 || got.CompletionTokens != 169 || got.CacheMissTokens != 47 {
		t.Fatalf("observed tokens = %#v", got)
	}
	if !bytes.Equal(plain.Body.Bytes(), observed.Body.Bytes()) {
		t.Fatalf("observed relay changed the stream:\nplain:    %q\nobserved: %q",
			plain.Body.String(), observed.Body.String())
	}
}

// TestStreamObservedSkipsCallbackWithoutUsage: a stream that never carries a
// usage object is not an observation, and the relay still succeeds.
func TestStreamObservedSkipsCallbackWithoutUsage(t *testing.T) {
	frames := `data: {"id":"c1","model":"m","choices":[{"index":0,"delta":{"content":"hi"}}]}

data: {"id":"c1","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}

data: [DONE]

`
	rec := httptest.NewRecorder()
	called := false
	if err := StreamObserved(rec, strings.NewReader(frames), func(Usage) { called = true }); err != nil {
		t.Fatalf("stream: %v", err)
	}
	if called {
		t.Fatal("observer called for a stream without usage")
	}
	if !strings.Contains(rec.Body.String(), "hi") {
		t.Fatalf("relay lost the content: %q", rec.Body.String())
	}
}
