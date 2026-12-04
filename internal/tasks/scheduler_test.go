package tasks

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"git.nite07.com/nite/workbuddy-gateway/internal/auth"
	"git.nite07.com/nite/workbuddy-gateway/internal/pool"
	"git.nite07.com/nite/workbuddy-gateway/internal/upstream"
)

// TestCheckinTaskRunsScriptAndUpdatesCredits covers the whole task path: the
// Go scheduler, the goja runtime, the host bindings and the pool update.
func TestCheckinTaskRunsScriptAndUpdatesCredits(t *testing.T) {
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.URL.Path)
		switch r.URL.Path {
		case "/v2/billing/meter/daily-checkin":
			_, _ = w.Write([]byte(`{"code":0,"msg":"ok","data":{}}`))
		case "/v2/billing/meter/get-user-resource":
			_, _ = w.Write([]byte(`{"code":0,"data":{"Response":{"Data":{"Accounts":[
				{"CapacitySize":100,"CapacityRemain":42,"CapacityUsed":58}]}}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	script := `
function run(ctx) {
  var r = checkin();
  return {ok: r.ok, already: r.already, uid: ctx.account.uid};
}`
	if err := os.WriteFile(filepath.Join(dir, "checkin.js"), []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}

	up := upstream.New()
	up.BillingBaseCN = srv.URL
	p := pool.New(pool.Options{})
	acct := &auth.Account{UID: "acc-1", AccessToken: "tok"}
	p.Sync([]*auth.Account{acct})

	s := New(Options{Dir: dir, AuthDir: t.TempDir(), Pool: p, Upstream: up, Now: time.Now})
	out, err := s.runOne(context.Background(), "checkin", script, acct)
	if err != nil {
		t.Fatalf("runOne: %v", err)
	}
	res, ok := out.(map[string]any)
	if !ok || res["ok"] != true {
		t.Fatalf("result = %#v", out)
	}
	if len(calls) != 2 {
		t.Fatalf("calls = %v", calls)
	}
	if got := p.Snapshot()[0].Credits; got != 42 {
		t.Fatalf("credits = %d, want 42", got)
	}
	_ = fmt.Sprint(calls)
}
