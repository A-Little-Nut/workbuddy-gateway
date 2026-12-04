package taskjs

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRunCallsHTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Test") != "1" {
			t.Errorf("missing header, got %q", r.Header.Get("X-Test"))
		}
		_, _ = w.Write([]byte(`{"credits":42}`))
	}))
	defer srv.Close()

	src := `
function run(ctx) {
  var r = http({method: "GET", url: ctx.url, headers: {"X-Test": "1"}});
  var body = JSON.parse(r.body);
  return {status: r.status, credits: body.credits};
}`
	out, err := New(Deps{}).Run(context.Background(), "test", src, map[string]any{"url": srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	got, ok := out.(map[string]any)
	if !ok {
		t.Fatalf("result type %T", out)
	}
	if got["status"].(int64) != 200 || got["credits"].(int64) != 42 {
		t.Fatalf("result = %+v", got)
	}
}

func TestRunRequiresRunFunction(t *testing.T) {
	if _, err := New(Deps{}).Run(context.Background(), "bad", `var x = 1;`, nil); err == nil {
		t.Fatal("expected error for missing run()")
	}
}

func TestRunHonoursCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := New(Deps{}).Run(ctx, "sleepy", `function run(ctx){ sleep(5000); }`, nil)
	if err == nil || !strings.Contains(err.Error(), "context canceled") {
		t.Fatalf("err = %v", err)
	}
}

func TestRunLogs(t *testing.T) {
	var lines []string
	rt := New(Deps{Logf: func(f string, a ...any) { lines = append(lines, f) }})
	if _, err := rt.Run(context.Background(), "log", `function run(ctx){ log("hi"); }`, nil); err != nil {
		t.Fatal(err)
	}
	if len(lines) != 1 {
		t.Fatalf("log lines = %d", len(lines))
	}
}
