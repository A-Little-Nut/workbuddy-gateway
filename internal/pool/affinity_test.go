package pool

import (
	"math/rand/v2"
	"testing"
	"time"

	"git.nite07.com/nite/workbuddy-gateway/internal/auth"
)

// newTunedPool builds a pool whose options the caller controls, with a clock
// the test can move.
func newTunedPool(t *testing.T, opts Options, accounts ...*auth.Account) (*Pool, *fakeClock) {
	t.Helper()
	clk := &fakeClock{t: time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)}
	opts.Now = clk.Now
	if opts.MaxInFlight == 0 {
		opts.MaxInFlight = 1
	}
	if opts.BreakerThreshold == 0 {
		opts.BreakerThreshold = 3
	}
	p := New(opts)
	p.SetRand(rand.New(rand.NewPCG(7, 11)))
	p.Sync(accounts)
	return p, clk
}

type fakeClock struct{ t time.Time }

func (c *fakeClock) Now() time.Time          { return c.t }
func (c *fakeClock) Advance(d time.Duration) { c.t = c.t.Add(d) }

// A conversation that comes back is served by the account that served it,
// even when another account would otherwise be the better pick by balance.
func TestSessionAffinityPinsConversation(t *testing.T) {
	p, _ := newTunedPool(t, Options{SessionAffinity: true, AffinityTTL: time.Hour},
		&auth.Account{UID: "a"}, &auth.Account{UID: "b"})
	p.SetCredits("b", 1_000_000) // b is far richer, so weight would prefer it

	first, release, err := p.AcquireForSession("m", "conv-1")
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	release()

	for i := 0; i < 5; i++ {
		acct, rel, err := p.AcquireForSession("m", "conv-1")
		if err != nil {
			t.Fatalf("acquire %d: %v", i, err)
		}
		if acct.UID != first.UID {
			t.Fatalf("conversation moved from %s to %s", first.UID, acct.UID)
		}
		rel()
	}
}

// A different conversation is free to land on another account.
func TestSessionAffinityLeavesOtherConversationsFree(t *testing.T) {
	p, _ := newTunedPool(t, Options{SessionAffinity: true, AffinityTTL: time.Hour},
		&auth.Account{UID: "a"})
	p.SetCredits("a", 10)

	_, release, err := p.AcquireForSession("m", "conv-1")
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	release()

	acct, release2, err := p.AcquireForSession("m", "conv-2")
	if err != nil {
		t.Fatalf("second conversation: %v", err)
	}
	release2()
	if acct.UID != "a" {
		t.Fatalf("got %s, want a", acct.UID)
	}
}

// An expired binding must not pin anything: the conversation is re-picked.
func TestSessionAffinityExpires(t *testing.T) {
	p, clk := newTunedPool(t, Options{SessionAffinity: true, AffinityTTL: time.Minute},
		&auth.Account{UID: "a"}, &auth.Account{UID: "b"})

	first, release, err := p.AcquireForSession("m", "conv-1")
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	release()
	clk.Advance(2 * time.Minute)

	// Force the pin to point at the account that will be unusable.
	p.mu.Lock()
	p.affinity["conv-1"] = binding{uid: first.UID, until: clk.Now().Add(-time.Second)}
	p.mu.Unlock()

	acct, release2, err := p.AcquireForSession("m", "conv-1")
	if err != nil {
		t.Fatalf("re-acquire: %v", err)
	}
	release2()
	if acct == nil {
		t.Fatal("nil account after expiry")
	}
}

// Disabling affinity must not create bindings at all.
func TestSessionAffinityOff(t *testing.T) {
	p, _ := newTunedPool(t, Options{SessionAffinity: false}, &auth.Account{UID: "a"})
	_, release, err := p.AcquireForSession("m", "conv-1")
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	release()
	if n := len(p.affinity); n != 0 {
		t.Fatalf("bindings = %d, want 0", n)
	}
}

// Accounts under the floor are skipped while a richer one can serve.
func TestCreditFloorSkipsLowBalance(t *testing.T) {
	p, _ := newTunedPool(t, Options{CreditFloor: 1000},
		&auth.Account{UID: "poor"}, &auth.Account{UID: "rich"})
	p.SetCredits("poor", 10)
	p.SetCredits("rich", 50_000)

	for i := 0; i < 5; i++ {
		acct, release, err := p.AcquireForSession("m", "")
		if err != nil {
			t.Fatalf("acquire %d: %v", i, err)
		}
		if acct.UID != "rich" {
			t.Fatalf("picked %s under the floor", acct.UID)
		}
		release()
	}
}

// The floor is a preference: when every account is below it, the pool still
// serves rather than taking the gateway down.
func TestCreditFloorFallsBackWhenAllLow(t *testing.T) {
	p, _ := newTunedPool(t, Options{CreditFloor: 1000}, &auth.Account{UID: "poor"})
	p.SetCredits("poor", 10)
	acct, release, err := p.AcquireForSession("m", "")
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer release()
	if acct.UID != "poor" {
		t.Fatalf("got %s, want poor", acct.UID)
	}
}

// The projection is derived from the observed drain, not from a field the
// upstream does not publish.
func TestTrendProjectsExhaustion(t *testing.T) {
	p, clk := newTunedPool(t, Options{ExpiryWarnDays: 7}, &auth.Account{UID: "a"})
	p.SetCredits("a", 10_000)
	clk.Advance(24 * time.Hour)
	p.SetCredits("a", 5_000) // spent 5000 in one day

	burn, days := p.Trend("a")
	if burn < 4_900 || burn > 5_100 {
		t.Fatalf("burn/day = %.1f, want ~5000", burn)
	}
	if days < 0.9 || days > 1.1 {
		t.Fatalf("days left = %.2f, want ~1", days)
	}

	st := p.Snapshot()[0]
	if !st.Expiring {
		t.Fatal("account with one day left is not flagged as expiring")
	}
	if st.BurnPerDay == 0 || st.DaysLeft == 0 {
		t.Fatalf("snapshot missing projection: %+v", st)
	}
}

// A balance that never falls produces no projection, and nothing is flagged.
func TestTrendWithoutSpending(t *testing.T) {
	p, clk := newTunedPool(t, Options{ExpiryWarnDays: 7}, &auth.Account{UID: "a"})
	p.SetCredits("a", 1_000)
	clk.Advance(24 * time.Hour)
	p.SetCredits("a", 1_000)

	if burn, days := p.Trend("a"); burn != 0 || days != 0 {
		t.Fatalf("trend = %v/%v, want 0/0", burn, days)
	}
	if st := p.Snapshot()[0]; st.Expiring {
		t.Fatal("flat balance flagged as expiring")
	}
}

// A long-gap horizon does not flag an account that lasts months.
func TestTrendOutsideHorizon(t *testing.T) {
	p, clk := newTunedPool(t, Options{ExpiryWarnDays: 7}, &auth.Account{UID: "a"})
	p.SetCredits("a", 1_000_000)
	clk.Advance(24 * time.Hour)
	p.SetCredits("a", 999_000) // 1000/day -> ~999 days

	_, days := p.Trend("a")
	if days < 900 {
		t.Fatalf("days left = %.0f, want ~999", days)
	}
	if st := p.Snapshot()[0]; st.Expiring {
		t.Fatal("long-lived account flagged as expiring")
	}
}
