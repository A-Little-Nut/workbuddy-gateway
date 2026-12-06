package tasks

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.nite07.com/nite/workbuddy-gateway/internal/auth"
	"git.nite07.com/nite/workbuddy-gateway/internal/pool"
	"git.nite07.com/nite/workbuddy-gateway/internal/store"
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
	out, err := s.runOne(context.Background(), "checkin", script, acct, &runOutcome{})
	if err != nil {
		t.Fatalf("runOne: %v", err)
	}
	res, ok := out.(map[string]any)
	if !ok || res["ok"] != true {
		t.Fatalf("result = %#v", out)
	}
	// Before the fix an unsampled pool left the delta empty. The check-in now
	// asks upstream for the balance first, so the run records what it earned.
	if len(calls) != 3 || !strings.HasSuffix(calls[1], "/daily-checkin") {
		t.Fatalf("calls = %v", calls)
	}
	if got := p.Snapshot()[0].Credits; got != 42 {
		t.Fatalf("credits = %d, want 42", got)
	}
	_ = fmt.Sprint(calls)
}

// checkinScript is the smallest task that exercises the check-in binding.
const checkinScript = `
function run(ctx) {
  var r = checkin();
  return {ok: r.ok, already: r.already, uid: ctx.account.uid};
}`

// writeAccountFile writes the credential document the scheduler discovers when
// it re-reads the auth directory.
func writeAccountFile(t *testing.T, dir, uid string) {
	t.Helper()
	doc := fmt.Sprintf("{\"uid\":%q,\"accessToken\":\"tok-%s\"}\n", uid, uid)
	if err := os.WriteFile(filepath.Join(dir, uid+".json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
}

// startBillingUpstream answers the check-in and the balance call. An account
// missing from remain gets a 401, which makes the run record a failure.
func startBillingUpstream(t *testing.T, remain map[string]int64) *upstream.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/billing/meter/daily-checkin":
			uid := r.Header.Get("X-User-Id")
			if _, ok := remain[uid]; !ok {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"code":401,"msg":"unauthorized"}`))
				return
			}
			_, _ = w.Write([]byte(`{"code":0,"msg":"ok","data":{}}`))
		case "/v2/billing/meter/get-user-resource":
			left, ok := remain[r.Header.Get("X-User-Id")]
			if !ok {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"code":401,"msg":"unauthorized"}`))
				return
			}
			fmt.Fprintf(w, `{"code":0,"data":{"Response":{"Data":{"Accounts":[{"CapacitySize":10000,"CapacityRemain":%d,"CapacityUsed":%d}]}}}}`,
				left, 10000-left)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	up := upstream.New()
	up.BillingBaseCN = srv.URL
	return up
}

// TestRunKindRecordsRun covers the store wiring end to end: one script, one
// account, one Run row carrying the observed reward.
func TestRunKindRecordsRun(t *testing.T) {
	scriptDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(scriptDir, "checkin.js"), []byte(checkinScript), 0o600); err != nil {
		t.Fatal(err)
	}
	authDir := t.TempDir()
	writeAccountFile(t, authDir, "acc-1")

	up := startBillingUpstream(t, map[string]int64{"acc-1": 1300})
	p := pool.New(pool.Options{})
	acct := &auth.Account{UID: "acc-1", AccessToken: "tok"}
	p.Sync([]*auth.Account{acct})
	p.SetCredits("acc-1", 500) // the delta is measured against this balance

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := New(Options{Dir: scriptDir, AuthDir: authDir, Pool: p, Upstream: up, Store: st, Now: time.Now})
	sum, err := s.RunKind(context.Background(), "checkin")
	if err != nil {
		t.Fatalf("RunKind: %v", err)
	}
	if sum.Accounts != 1 || sum.OK != 1 || sum.Failed != 0 {
		t.Fatalf("summary = %+v, want 1 account, 1 ok", sum)
	}

	runs, err := st.Runs(0)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 {
		t.Fatalf("store holds %d runs, want 1", len(runs))
	}
	got := runs[0]
	if got.Task != "checkin" || got.Account != "acc-1" || !got.OK {
		t.Fatalf("run = %+v, want a successful checkin for acc-1", got)
	}
	if got.Delta != 800 {
		t.Fatalf("delta = %d, want 800", got.Delta)
	}
	if got.At.IsZero() {
		t.Fatal("run has no timestamp")
	}
	if got.Elapsed < 0 {
		t.Fatalf("elapsed = %d, want >= 0", got.Elapsed)
	}
}

// TestRunKindRecordsFailure keeps the rejected credentials visible: the run is
// stored as failed with the upstream reason, not dropped.
func TestRunKindRecordsFailure(t *testing.T) {
	scriptDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(scriptDir, "checkin.js"), []byte(checkinScript), 0o600); err != nil {
		t.Fatal(err)
	}
	authDir := t.TempDir()
	writeAccountFile(t, authDir, "acc-bad")

	up := startBillingUpstream(t, map[string]int64{}) // no account is known
	p := pool.New(pool.Options{})
	p.Sync([]*auth.Account{{UID: "acc-bad", AccessToken: "tok"}})
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := New(Options{Dir: scriptDir, AuthDir: authDir, Pool: p, Upstream: up, Store: st, Now: time.Now})
	sum, err := s.RunKind(context.Background(), "checkin")
	if err != nil {
		t.Fatalf("RunKind: %v", err)
	}
	if sum.Failed != 1 || sum.OK != 0 {
		t.Fatalf("summary = %+v, want 1 failed", sum)
	}
	runs, err := st.Runs(0)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || runs[0].OK {
		t.Fatalf("runs = %+v, want one failed run", runs)
	}
	if strings.TrimSpace(runs[0].Detail) == "" {
		t.Fatal("failed run carries no detail")
	}
}

// TestRunKindWithoutStoreDoesNotPanic covers the unconfigured case: the task
// still runs, there is simply nowhere to write the record.
func TestRunKindWithoutStoreDoesNotPanic(t *testing.T) {
	scriptDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(scriptDir, "checkin.js"), []byte(checkinScript), 0o600); err != nil {
		t.Fatal(err)
	}
	authDir := t.TempDir()
	writeAccountFile(t, authDir, "acc-1")

	up := startBillingUpstream(t, map[string]int64{"acc-1": 800})
	p := pool.New(pool.Options{})
	p.Sync([]*auth.Account{{UID: "acc-1", AccessToken: "tok"}})
	s := New(Options{Dir: scriptDir, AuthDir: authDir, Pool: p, Upstream: up, Now: time.Now})
	if _, err := s.RunKind(context.Background(), "checkin"); err != nil {
		t.Fatalf("RunKind: %v", err)
	}
}

// TestRunKindMissingScriptIsAnError lets the caller explain why nothing ran.
func TestRunKindMissingScriptIsAnError(t *testing.T) {
	s := New(Options{Dir: t.TempDir(), AuthDir: t.TempDir(), Pool: pool.New(pool.Options{}), Upstream: upstream.New(), Now: time.Now})
	if _, err := s.RunKind(context.Background(), "checkin"); err == nil {
		t.Fatal("missing script did not report an error")
	}
}

// TestHoursSorted pins the order the plan dialog and the page render.
func TestHoursSorted(t *testing.T) {
	s := New(Options{Hours: map[string][]int{"checkin": {21, 9}}})
	if got := fmt.Sprint(s.Hours("checkin")); got != "[9 21]" {
		t.Fatalf("hours = %s, want [9 21]", got)
	}
	if got := s.Hours("activity"); len(got) != 0 {
		t.Fatalf("unscheduled kind returned %v", got)
	}
}

func TestCheckinInactiveRecordsFriendlyReason(t *testing.T) {
	scriptDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(scriptDir, "checkin.js"), []byte(checkinScript), 0o600); err != nil {
		t.Fatal(err)
	}
	authDir := t.TempDir()
	writeAccountFile(t, authDir, "acc-1")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/billing/meter/daily-checkin":
			_, _ = w.Write([]byte(`{"code":10001,"msg":"签到活动未开启或已过期"}`))
		case "/v2/billing/meter/get-user-resource":
			_, _ = w.Write([]byte(`{"code":0,"data":{"Response":{"Data":{"Accounts":[{"CapacitySize":100,"CapacityRemain":50,"CapacityUsed":50}]}}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	up := upstream.New()
	up.BillingBaseCN = srv.URL
	p := pool.New(pool.Options{})
	p.Sync([]*auth.Account{{UID: "acc-1", AccessToken: "tok-acc-1"}})
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	s := New(Options{Dir: scriptDir, AuthDir: authDir, Pool: p, Upstream: up, Store: st, Now: time.Now})
	sum, err := s.RunKind(context.Background(), "checkin")
	if err != nil {
		t.Fatalf("RunKind: %v", err)
	}
	if sum.Failed != 1 || sum.OK != 0 {
		t.Fatalf("summary = %+v, want 1 failed", sum)
	}
	runs, err := st.Runs(0)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || runs[0].OK || runs[0].Detail != "签到活动未开启或已过期" {
		t.Fatalf("runs = %+v, want detail 签到活动未开启或已过期", runs)
	}
}
