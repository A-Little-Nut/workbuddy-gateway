package pool

import (
	"math/rand/v2"
	"path/filepath"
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
