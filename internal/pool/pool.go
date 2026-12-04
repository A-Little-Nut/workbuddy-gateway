// Package pool holds the account pool: which account serves the next request,
// how long a failing account rests, and what survives a restart.
package pool

import (
	"errors"
	"math/rand/v2"
	"sort"
	"sync"
	"time"

	"git.nite07.com/nite/workbuddy-gateway/internal/auth"
)

// ErrNoAccount means every account is disabled, cooling down or saturated.
var ErrNoAccount = errors.New("pool: no usable account")

// Options tunes selection and cooldowns.
type Options struct {
	MinPickGap        time.Duration
	MaxInFlight       int
	SoftCooldown      time.Duration
	SoftCooldownMax   time.Duration
	HardCooldown      time.Duration
	BreakerThreshold  int
	BreakerCooldown   time.Duration
	IdleWeightPerHour float64
	IdleWeightMax     float64
	Now               func() time.Time
}

type entry struct {
	account *auth.Account

	credits         int64
	lastUsed        time.Time
	coolingUntil    time.Time
	breakerUntil    time.Time
	disabled        bool // set by the gateway
	manualDisabled  bool // set by the operator
	reason          string
	inFlight        int
	success         int64
	errors          int64
	consecutiveErrs int
	authFails       int
	modelBlocked    map[string]time.Time
}

// Pool is safe for concurrent use.
type Pool struct {
	mu    sync.RWMutex
	opts  Options
	byUID map[string]*entry
	rnd   *rand.Rand
}

// New returns an empty pool.
func New(opts Options) *Pool {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Pool{
		opts:  opts,
		byUID: make(map[string]*entry),
		// Deterministic per process start is not required, but a seeded source
		// keeps tests reproducible through SetRand.
		rnd: rand.New(rand.NewPCG(uint64(time.Now().UnixNano()), 0x9e3779b9)),
	}
}

// SetRand swaps the random source. Tests only.
func (p *Pool) SetRand(r *rand.Rand) { p.mu.Lock(); p.rnd = r; p.mu.Unlock() }

// Sync aligns the pool with the given accounts: new ones are added, existing
// ones keep their runtime state with the credential refreshed, and accounts no
// longer present are dropped.
func (p *Pool) Sync(accounts []*auth.Account) {
	p.mu.Lock()
	defer p.mu.Unlock()
	seen := make(map[string]struct{}, len(accounts))
	for _, a := range accounts {
		seen[a.UID] = struct{}{}
		if e, ok := p.byUID[a.UID]; ok {
			e.account = a
			continue
		}
		p.byUID[a.UID] = &entry{account: a}
	}
	for uid := range p.byUID {
		if _, ok := seen[uid]; !ok {
			delete(p.byUID, uid)
		}
	}
}

// Len reports how many accounts the pool holds.
func (p *Pool) Len() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return len(p.byUID)
}

func (p *Pool) now() time.Time { return p.opts.Now() }

// healthy reports whether the account may serve a request right now.
func (p *Pool) healthy(e *entry, now time.Time) bool {
	return p.healthyForModel(e, now, "")
}

// healthyForModel also rejects accounts that this model is currently blocked
// for: a model one account cannot reach must not take the whole account out of
// service.
func (p *Pool) healthyForModel(e *entry, now time.Time, model string) bool {
	if e.disabled || e.manualDisabled {
		return false
	}
	if model != "" {
		if until, ok := e.modelBlocked[model]; ok && now.Before(until) {
			return false
		}
	}
	if now.Before(e.coolingUntil) || now.Before(e.breakerUntil) {
		return false
	}
	if p.opts.MaxInFlight > 0 && e.inFlight >= p.opts.MaxInFlight {
		return false
	}
	return true
}

// weight is the three-factor score: credits share, idle compensation, and the
// account's manual multiplier. Cooldowns and saturation are hard filters
// applied before this, so weight never overrides them.
func (p *Pool) weight(e *entry, maxCredits int64, now time.Time) float64 {
	w := 1.0
	if maxCredits > 0 && e.credits > 0 {
		w += float64(e.credits) / float64(maxCredits) * 10
	}
	if e.lastUsed.IsZero() {
		w += p.opts.IdleWeightMax
	} else if hours := now.Sub(e.lastUsed).Hours(); hours > 0 {
		idle := hours * p.opts.IdleWeightPerHour
		if idle > p.opts.IdleWeightMax {
			idle = p.opts.IdleWeightMax
		}
		w += idle
	}
	return w * e.account.PickWeight()
}

// Acquire picks an account and reserves one in-flight slot. The caller must
// call the returned release function exactly once.
func (p *Pool) Acquire() (*auth.Account, func(), error) { return p.AcquireFor("") }

// AcquireFor picks an account that can serve the given model.
func (p *Pool) AcquireFor(model string) (*auth.Account, func(), error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()

	var (
		maxCredits int64
		cands      []*entry
	)
	for _, e := range p.byUID {
		if !p.healthyForModel(e, now, model) {
			continue
		}
		// Anti-thundering-herd: skip accounts picked microseconds ago, unless
		// that would leave nothing to choose from.
		if p.opts.MinPickGap > 0 && !e.lastUsed.IsZero() && now.Sub(e.lastUsed) < p.opts.MinPickGap {
			continue
		}
		if e.credits > maxCredits {
			maxCredits = e.credits
		}
		cands = append(cands, e)
	}
	if len(cands) == 0 {
		// Second pass without the anti-herd filter, so a small pool with a
		// tight gap still serves.
		for _, e := range p.byUID {
			if p.healthyForModel(e, now, model) {
				if e.credits > maxCredits {
					maxCredits = e.credits
				}
				cands = append(cands, e)
			}
		}
	}
	if len(cands) == 0 {
		return nil, nil, ErrNoAccount
	}

	chosen := p.pickWeighted(cands, maxCredits, now)
	chosen.inFlight++
	chosen.lastUsed = now
	uid := chosen.account.UID
	return chosen.account, func() { p.release(uid) }, nil
}

// pickWeighted keeps a top-5 shortlist and draws from it by weight, which
// spreads load without letting a single high-credit account monopolise.
func (p *Pool) pickWeighted(cands []*entry, maxCredits int64, now time.Time) *entry {
	type scored struct {
		e *entry
		w float64
	}
	list := make([]scored, 0, len(cands))
	for _, e := range cands {
		list = append(list, scored{e, p.weight(e, maxCredits, now)})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].w > list[j].w })
	if len(list) > 5 {
		list = list[:5]
	}
	total := 0.0
	for _, s := range list {
		total += s.w
	}
	if total <= 0 {
		return list[p.rnd.IntN(len(list))].e
	}
	draw := p.rnd.Float64() * total
	for _, s := range list {
		draw -= s.w
		if draw <= 0 {
			return s.e
		}
	}
	return list[len(list)-1].e
}

func (p *Pool) release(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok && e.inFlight > 0 {
		e.inFlight--
	}
}

// Success records a served request and clears transient cooldowns.
func (p *Pool) Success(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		e.success++
		e.consecutiveErrs = 0
		e.authFails = 0
		e.breakerUntil = time.Time{}
		e.coolingUntil = time.Time{}
		e.reason = ""
	}
}

// Fail records a failed request and applies a cooldown. kind selects the
// cooldown length; "breaker" is applied automatically after consecutive errors.
func (p *Pool) Fail(uid string, cooldown time.Duration, reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return
	}
	e.errors++
	e.consecutiveErrs++
	if cooldown > 0 {
		until := p.now().Add(cooldown)
		if until.After(e.coolingUntil) {
			e.coolingUntil = until
			e.reason = reason
		}
	}
	if p.opts.BreakerThreshold > 0 && e.consecutiveErrs >= p.opts.BreakerThreshold {
		e.breakerUntil = p.now().Add(p.opts.BreakerCooldown)
		if e.reason == "" {
			e.reason = "breaker"
		}
		e.consecutiveErrs = 0
	}
}

// Disable takes an account out of rotation.
func (p *Pool) Disable(uid string, manual bool, reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return
	}
	if manual {
		e.manualDisabled = true
	} else {
		e.disabled = true
	}
	e.reason = reason
}

// Enable clears both the manual and the automatic disable flags.
func (p *Pool) Enable(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		e.disabled = false
		e.manualDisabled = false
		e.reason = ""
	}
}

// ClearCooldown drops cooldown, breaker and reason for one account.
func (p *Pool) ClearCooldown(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		e.coolingUntil = time.Time{}
		e.breakerUntil = time.Time{}
		e.consecutiveErrs = 0
		e.reason = ""
	}
}

// SetCredits records the balance seen for an account.
func (p *Pool) SetCredits(uid string, credits int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		e.credits = credits
	}
}

// Servable reports whether at least one account could take a request.
func (p *Pool) Servable() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	now := p.now()
	for _, e := range p.byUID {
		if p.healthy(e, now) {
			return true
		}
	}
	return false
}

// CooldownOnly parks an account without counting an error. Some upstream
// rejections say nothing about the account's health (a 404 for a resource that
// moved, a rate window already accounted for) and must not feed the breaker:
// enough of them in a row would otherwise disable a perfectly good account.
func (p *Pool) CooldownOnly(uid string, d time.Duration, reason string) {
	if d <= 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return
	}
	until := p.now().Add(d)
	if until.After(e.coolingUntil) {
		e.coolingUntil = until
		e.reason = reason
	}
}
