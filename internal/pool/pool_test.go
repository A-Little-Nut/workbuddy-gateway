package pool

import (
	"errors"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.nite07.com/nite/workbuddy-gateway/internal/auth"
)

func newPool(t *testing.T, accounts ...*auth.Account) *Pool {
	t.Helper()
	p := New(Options{
		MaxInFlight:       1,
		SoftCooldown:      10 * time.Minute,
		BreakerThreshold:  3,
		BreakerCooldown:   time.Minute,
		IdleWeightMax:     5,
		IdleWeightPerHour: 1,
	})
	p.SetRand(rand.New(rand.NewPCG(7, 11)))
	p.Sync(accounts)
	return p
}

func TestAcquireRespectsInFlightLimit(t *testing.T) {
	p := newPool(t, &auth.Account{UID: "a"})
	if _, _, err := p.Acquire(); err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	if _, _, err := p.Acquire(); err != ErrNoAccount {
		t.Fatalf("second acquire = %v, want ErrNoAccount", err)
	}
}

func TestCooldownBlocksAndClears(t *testing.T) {
	p := newPool(t, &auth.Account{UID: "a"})
	p.Fail("a", 10*time.Minute, "rate limited")
	if _, _, err := p.Acquire(); err != ErrNoAccount {
		t.Fatalf("cooling account still picked: %v", err)
	}
	if got := p.Snapshot()[0]; !got.Cooling || got.Reason != "rate limited" {
		t.Fatalf("snapshot = %+v", got)
	}
	p.ClearCooldown("a")
	if _, _, err := p.Acquire(); err != nil {
		t.Fatalf("after clear: %v", err)
	}
}

func TestBreakerOpensAfterConsecutiveFailures(t *testing.T) {
	p := newPool(t, &auth.Account{UID: "a"})
	for i := 0; i < 3; i++ {
		p.Fail("a", 0, "boom")
	}
	st := p.Snapshot()[0]
	if !st.Cooling {
		t.Fatalf("breaker did not open: %+v", st)
	}
}

func TestManualDisableAndEnable(t *testing.T) {
	p := newPool(t, &auth.Account{UID: "a"})
	p.Disable("a", true, "operator")
	if _, _, err := p.Acquire(); err != ErrNoAccount {
		t.Fatalf("disabled account picked: %v", err)
	}
	p.Enable("a")
	if _, _, err := p.Acquire(); err != nil {
		t.Fatalf("after enable: %v", err)
	}
}

func TestHigherCreditsPickedMoreOften(t *testing.T) {
	p := New(Options{IdleWeightMax: 5})
	p.SetRand(rand.New(rand.NewPCG(1, 2)))
	p.Sync([]*auth.Account{{UID: "rich"}, {UID: "poor"}})
	p.SetCredits("rich", 1000)
	p.SetCredits("poor", 10)

	counts := map[string]int{}
	for i := 0; i < 400; i++ {
		a, release, err := p.Acquire()
		if err != nil {
			t.Fatal(err)
		}
		counts[a.UID]++
		release()
	}
	if counts["rich"] <= counts["poor"] {
		t.Fatalf("weighting did not favour credits: %v", counts)
	}
}

func TestSaveLoadState(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	p := newPool(t, &auth.Account{UID: "a"})
	p.SetCredits("a", 42)
	p.Fail("a", time.Hour, "quota")
	if err := p.SaveState(path); err != nil {
		t.Fatal(err)
	}

	restored := newPool(t, &auth.Account{UID: "a"})
	if err := restored.LoadState(path); err != nil {
		t.Fatal(err)
	}
	st := restored.Snapshot()[0]
	if st.Credits != 42 || !st.Cooling || st.Reason != "quota" {
		t.Fatalf("restored = %+v", st)
	}
}

// A higher priority wins even when the lower band has far more credits and the
// favourite was picked a moment ago: priority is a band, and the credit/idle
// weight and the pick gap only order accounts inside that band.
func TestHigherPriorityPickedFirst(t *testing.T) {
	p, _ := newTunedPool(t, Options{
		IdleWeightMax:     5,
		IdleWeightPerHour: 1,
		MinPickGap:        time.Hour,
	}, &auth.Account{UID: "backup"}, &auth.Account{UID: "favourite"})
	p.SetPriority("favourite", 10)
	p.SetCredits("backup", 1_000_000)

	for i := 0; i < 20; i++ {
		acct, release, err := p.Acquire()
		if err != nil {
			t.Fatalf("acquire %d: %v", i, err)
		}
		if acct.UID != "favourite" {
			t.Fatalf("pick %d = %s, want favourite", i, acct.UID)
		}
		release()
	}
}

// Equal priorities keep the old rules: the anti-herd gap hands the next pick to
// the other account, and the weighted draw still favours the richer one.
func TestSamePriorityKeepsPickGap(t *testing.T) {
	p, _ := newTunedPool(t, Options{MinPickGap: time.Hour},
		&auth.Account{UID: "a"}, &auth.Account{UID: "b"})

	first, release, err := p.Acquire()
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	release()
	second, release2, err := p.Acquire()
	if err != nil {
		t.Fatalf("second acquire: %v", err)
	}
	release2()
	if second.UID == first.UID {
		t.Fatalf("pick gap was ignored: both picks went to %s", first.UID)
	}
}

func TestSamePriorityKeepsWeighting(t *testing.T) {
	p, _ := newTunedPool(t, Options{IdleWeightMax: 5},
		&auth.Account{UID: "rich"}, &auth.Account{UID: "poor"})
	p.SetPriority("rich", 3)
	p.SetPriority("poor", 3)
	p.SetCredits("rich", 1000)
	p.SetCredits("poor", 10)

	counts := map[string]int{}
	for i := 0; i < 400; i++ {
		acct, release, err := p.Acquire()
		if err != nil {
			t.Fatalf("acquire %d: %v", i, err)
		}
		counts[acct.UID]++
		release()
	}
	if counts["rich"] <= counts["poor"] {
		t.Fatalf("weighting did not favour credits inside the band: %v", counts)
	}
}

// A favourite that cannot serve right now is not a reason to fail: the next
// band serves until the favourite recovers.
func TestPriorityFallsBackWhenFavouriteUnavailable(t *testing.T) {
	cases := []struct {
		name   string
		breaks func(t *testing.T, p *Pool)
	}{
		{"cooling", func(t *testing.T, p *Pool) {
			p.Fail("favourite", time.Hour, "rate limited")
		}},
		{"disabled", func(t *testing.T, p *Pool) {
			p.Disable("favourite", true, "operator")
		}},
		{"breaker", func(t *testing.T, p *Pool) {
			for i := 0; i < 3; i++ {
				p.Fail("favourite", 0, "boom")
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := newTunedPool(t, Options{BreakerCooldown: time.Minute},
				&auth.Account{UID: "favourite"}, &auth.Account{UID: "backup"})
			if err := p.SetPriority("favourite", 100); err != nil {
				t.Fatal(err)
			}
			tc.breaks(t, p)

			acct, release, err := p.Acquire()
			if err != nil {
				t.Fatalf("acquire while favourite is unavailable: %v", err)
			}
			if acct.UID != "backup" {
				t.Fatalf("picked %s, want backup", acct.UID)
			}
			release()

			p.Enable("favourite")
			p.ClearCooldown("favourite")
			acct, release, err = p.Acquire()
			if err != nil {
				t.Fatalf("acquire after recovery: %v", err)
			}
			release()
			if acct.UID != "favourite" {
				t.Fatalf("after recovery picked %s, want favourite", acct.UID)
			}
		})
	}
}

// Priority affects the next pick, not the request already running: a saturated
// favourite is skipped and the request goes to the next band.
func TestPriorityDoesNotPreemptInFlight(t *testing.T) {
	p, _ := newTunedPool(t, Options{MaxInFlight: 1},
		&auth.Account{UID: "favourite"}, &auth.Account{UID: "backup"})
	p.SetPriority("favourite", 10)

	acct, release, err := p.Acquire()
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	if acct.UID != "favourite" {
		t.Fatalf("first pick = %s, want favourite", acct.UID)
	}
	second, release2, err := p.Acquire()
	if err != nil {
		t.Fatalf("second acquire: %v", err)
	}
	release2()
	release()
	if second.UID != "backup" {
		t.Fatalf("second pick = %s, want backup while favourite is saturated", second.UID)
	}
}

func TestPriorityPersists(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	p := newPool(t, &auth.Account{UID: "a"}, &auth.Account{UID: "b"})
	if err := p.SetPriority("a", 42); err != nil {
		t.Fatal(err)
	}
	p.SetCredits("b", 1_000_000)
	if err := p.SaveState(path); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"priority": 42`) {
		t.Fatalf("state file lost the priority: %s", raw)
	}

	restored := newPool(t, &auth.Account{UID: "a"}, &auth.Account{UID: "b"})
	if err := restored.LoadState(path); err != nil {
		t.Fatal(err)
	}
	if got := restored.Priority("a"); got != 42 {
		t.Fatalf("priority after reload = %d, want 42", got)
	}
	if got := restored.Snapshot()[0].Priority; got != 42 {
		t.Fatalf("snapshot priority after reload = %d, want 42", got)
	}
	acct, release, err := restored.Acquire()
	if err != nil {
		t.Fatalf("acquire after reload: %v", err)
	}
	release()
	if acct.UID != "a" {
		t.Fatalf("restored priority did not drive selection: picked %s", acct.UID)
	}
}

// The auth-directory watcher calls Sync when a credential is refreshed; a
// refreshed token must not reset the operator's priority.
func TestPrioritySurvivesSync(t *testing.T) {
	p := newPool(t, &auth.Account{UID: "a", Nickname: "old"})
	if err := p.SetPriority("a", 8); err != nil {
		t.Fatal(err)
	}
	p.Sync([]*auth.Account{{UID: "a", Nickname: "new"}})
	if got := p.Priority("a"); got != 8 {
		t.Fatalf("priority after Sync = %d, want 8", got)
	}
	if got := p.Snapshot()[0].Nickname; got != "new" {
		t.Fatalf("Sync did not refresh the account: nickname = %q", got)
	}
}

func TestSetPriorityRejectsOutOfRange(t *testing.T) {
	p := newPool(t, &auth.Account{UID: "a"})
	for _, bad := range []int{-1, 101} {
		if err := p.SetPriority("a", bad); !errors.Is(err, ErrPriorityRange) {
			t.Fatalf("SetPriority(%d) = %v, want ErrPriorityRange", bad, err)
		}
		if got := p.Priority("a"); got != 0 {
			t.Fatalf("rejected priority %d changed the value to %d", bad, got)
		}
	}
	for _, good := range []int{PriorityMin, PriorityMax} {
		if err := p.SetPriority("a", good); err != nil {
			t.Fatalf("SetPriority(%d): %v", good, err)
		}
		if got := p.Priority("a"); got != good {
			t.Fatalf("Priority() = %d, want %d", got, good)
		}
	}
	if err := p.SetPriority("missing", 5); err != nil {
		t.Fatalf("unknown uid should be a no-op: %v", err)
	}
	if got := p.Priority("missing"); got != 0 {
		t.Fatalf("Priority(missing) = %d, want 0", got)
	}
}

// seedExpiringPair records one day of balance history: urgent is draining fast
// enough to run out inside a week, stable is not. Two samples is the minimum
// the projection needs.
func seedExpiringPair(t *testing.T, p *Pool, clk *fakeClock) {
	t.Helper()
	p.SetCredits("urgent", 1000)
	p.SetCredits("stable", 1_000_000)
	clk.Advance(24 * time.Hour)
	p.SetCredits("urgent", 200)     // 800/day → 0.25 days left
	p.SetCredits("stable", 999_000) // 1000/day → 999 days left
}

func TestPreferExpiringPicksSoonToRunOutAccount(t *testing.T) {
	p, clk := newTunedPool(t, Options{PreferExpiring: true, ExpiryWarnDays: 7},
		&auth.Account{UID: "urgent"}, &auth.Account{UID: "stable"})
	seedExpiringPair(t, p, clk)

	expiring := map[string]bool{}
	for _, st := range p.Snapshot() {
		expiring[st.UID] = st.Expiring
	}
	if !expiring["urgent"] || expiring["stable"] {
		t.Fatalf("expiry flags = %v, want only urgent", expiring)
	}

	for i := 0; i < 10; i++ {
		acct, release, err := p.Acquire()
		if err != nil {
			t.Fatalf("acquire %d: %v", i, err)
		}
		if acct.UID != "urgent" {
			t.Fatalf("pick %d = %s, want urgent", i, acct.UID)
		}
		release()
	}
}

// With the switch off, the existing weighted draw is untouched: the richer
// account still wins most picks even though it is far from running out.
func TestPreferExpiringOffKeepsExistingWeighting(t *testing.T) {
	p, clk := newTunedPool(t, Options{ExpiryWarnDays: 7},
		&auth.Account{UID: "urgent"}, &auth.Account{UID: "stable"})
	seedExpiringPair(t, p, clk)

	counts := map[string]int{}
	for i := 0; i < 400; i++ {
		acct, release, err := p.Acquire()
		if err != nil {
			t.Fatalf("acquire %d: %v", i, err)
		}
		counts[acct.UID]++
		release()
	}
	if counts["stable"] <= counts["urgent"] {
		t.Fatalf("expiry preference leaked into the default weighting: %v", counts)
	}
}

// A manual priority remains the outer order: the operator can still pin an
// account that is not close to running out.
func TestPreferExpiringStaysInsidePriorityBand(t *testing.T) {
	p, clk := newTunedPool(t, Options{PreferExpiring: true, ExpiryWarnDays: 7},
		&auth.Account{UID: "urgent"}, &auth.Account{UID: "stable"})
	if err := p.SetPriority("stable", 10); err != nil {
		t.Fatal(err)
	}
	seedExpiringPair(t, p, clk)

	acct, release, err := p.Acquire()
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	release()
	if acct.UID != "stable" {
		t.Fatalf("picked %s, want the manually preferred stable account", acct.UID)
	}
}

// The expiry band is built from healthy accounts, so an unavailable urgent
// account falls through to the rest of its priority band like any other pick.
func TestPreferExpiringFallsBackWhenUrgentUnavailable(t *testing.T) {
	p, clk := newTunedPool(t, Options{PreferExpiring: true, ExpiryWarnDays: 7},
		&auth.Account{UID: "urgent"}, &auth.Account{UID: "stable"})
	seedExpiringPair(t, p, clk)
	p.Fail("urgent", time.Hour, "rate limited")

	acct, release, err := p.Acquire()
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	release()
	if acct.UID != "stable" {
		t.Fatalf("picked %s, want stable while urgent is cooling", acct.UID)
	}
}

// A zero warning horizon disables the warning and the preference together; no
// account is treated as expiring.
func TestPreferExpiringNeedsWarningHorizon(t *testing.T) {
	p, clk := newTunedPool(t, Options{PreferExpiring: true, ExpiryWarnDays: 0},
		&auth.Account{UID: "urgent"}, &auth.Account{UID: "stable"})
	seedExpiringPair(t, p, clk)

	for _, st := range p.Snapshot() {
		if st.Expiring {
			t.Fatalf("account %s flagged as expiring with a zero horizon", st.UID)
		}
	}
	p.mu.RLock()
	cands := p.candidatesLocked("", clk.Now())
	p.mu.RUnlock()
	if len(cands) != 2 {
		t.Fatalf("candidates with a zero horizon = %d, want both accounts", len(cands))
	}
}
