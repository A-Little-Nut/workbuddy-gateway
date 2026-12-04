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

// ErrPriorityRange is returned by SetPriority for a value outside
// PriorityMin..PriorityMax.
var ErrPriorityRange = errors.New("pool: priority out of range")

// Priority bounds. A priority is the operator's preference for which account
// serves the next request, not a share of the traffic: a higher value wins
// outright, and accounts in the winning band are ordered by the pool's usual
// weight. Zero is the default for every account.
const (
	PriorityMin = 0
	PriorityMax = 100
)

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
	// SessionAffinity pins a conversation to the account that served it.
	SessionAffinity bool
	AffinityTTL     time.Duration
	// CreditFloor keeps accounts below this balance out of rotation.
	CreditFloor int64
	// ExpiryWarnDays is the horizon for the projected-exhaustion warning.
	ExpiryWarnDays int
	// PreferExpiring moves accounts whose projected exhaustion is inside
	// ExpiryWarnDays ahead of the rest of their priority band. It is opt-in and
	// changes nothing when the horizon is zero or no account is inside it.
	PreferExpiring bool
	Now            func() time.Time
}

// creditSample is one observed balance, used to project when it runs out.
// The upstream publishes no expiry date, so the projection is the only honest
// answer to "when does this balance go away".
type creditSample struct {
	at      time.Time
	credits int64
}

// affinityTTL is how long a conversation stays pinned to its account.
const affinityTTL = 30 * time.Minute

// maxCreditSamples bounds the per-account history. At the refresh cadence the
// gateway uses it covers a day, which is long enough for a stable rate.
const maxCreditSamples = 48

type entry struct {
	account *auth.Account

	credits         int64
	lastUsed        time.Time
	coolingUntil    time.Time
	breakerUntil    time.Time
	disabled        bool // set by the gateway
	manualDisabled  bool // set by the operator
	priority        int  // operator preference; higher is picked first
	reason          string
	inFlight        int
	success         int64
	errors          int64
	consecutiveErrs int
	authFails       int
	modelBlocked    map[string]time.Time
	samples         []creditSample
}

// binding records which account served a conversation and until when.
type binding struct {
	uid   string
	until time.Time
}

// Pool is safe for concurrent use.
type Pool struct {
	mu    sync.RWMutex
	opts  Options
	byUID map[string]*entry
	rnd   *rand.Rand
	// affinity maps conversation id -> account. Guarded by mu.
	affinity map[string]binding
}

// New returns an empty pool.
func New(opts Options) *Pool {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Pool{
		opts:     opts,
		byUID:    make(map[string]*entry),
		affinity: make(map[string]binding),
		// Deterministic per process start is not required, but a seeded source
		// keeps tests reproducible through SetRand.
		rnd: rand.New(rand.NewPCG(uint64(time.Now().UnixNano()), 0x9e3779b9)),
	}
}

// SetRand swaps the random source. Tests only.
func (p *Pool) SetRand(r *rand.Rand) { p.mu.Lock(); p.rnd = r; p.mu.Unlock() }

// SetPriority records the operator's preference for one account. Higher
// priorities are picked first; equal priorities fall back to the existing
// weighted selection. It is not preemption: a request already in flight keeps
// its account, and the value only affects the next Acquire. The value lives in
// the pool's state file rather than the credential file, because a token
// refresh rewrites the latter.
//
// An unknown uid is a no-op, matching the other setters; a value outside
// PriorityMin..PriorityMax returns ErrPriorityRange.
func (p *Pool) SetPriority(uid string, priority int) error {
	if priority < PriorityMin || priority > PriorityMax {
		return ErrPriorityRange
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		e.priority = priority
	}
	return nil
}

// Priority returns the operator priority for one account, zero when unset or
// unknown.
func (p *Pool) Priority(uid string) int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if e, ok := p.byUID[uid]; ok {
		return e.priority
	}
	return 0
}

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
// account's manual multiplier. Priority, the expiry preference, cooldowns and
// saturation are filters applied before this, so weight only orders accounts
// inside one priority band.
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
	return p.AcquireForSession(model, "")
}

// AcquireForSession is AcquireFor with a conversation id. When session
// affinity is on and the conversation is still bound to a healthy account,
// that account is used again: the upstream keeps one context per conversation,
// and rotating mid-thread loses it.
func (p *Pool) AcquireForSession(model, conversationID string) (*auth.Account, func(), error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()

	if e := p.pinnedLocked(conversationID, model, now); e != nil {
		e.inFlight++
		e.lastUsed = now
		return e.account, func() { p.release(conversationID, e.account.UID) }, nil
	}

	cands := p.candidatesLocked(model, now)
	if len(cands) == 0 {
		return nil, nil, ErrNoAccount
	}
	var maxCredits int64
	for _, e := range cands {
		if e.credits > maxCredits {
			maxCredits = e.credits
		}
	}

	chosen := p.pickWeighted(cands, maxCredits, now)
	chosen.inFlight++
	chosen.lastUsed = now
	uid := chosen.account.UID
	p.bindLocked(conversationID, uid, now)
	return chosen.account, func() { p.release(conversationID, uid) }, nil
}

// candidatesLocked returns the accounts the next request may use.
//
// Priority is a band, not a score. Only the highest band that contains a
// healthy account is considered, so a cooling, disabled or breaker-open
// favourite falls through to the next band instead of stalling the pool. That
// fallback is a property of this pick only: it never interrupts a request that
// is already running on another account.
//
// When PreferExpiring is on, accounts inside the expiry warning horizon form a
// temporary band inside the priority band and are picked before the rest of it.
// Manual priority remains the outer order; the expiry band is formed before the
// credit floor and MinPickGap preferences for the same reason priority is,
// because neither preference may hand the pick back to an account whose balance
// is not at risk.
//
// Inside the band the pre-existing preferences keep their meaning. Accounts
// below the credit floor and accounts picked within MinPickGap are skipped
// while another account in the same band can serve; if every account in the
// band is filtered out, the band is used anyway, because both are preferences
// and neither may empty the pool. The weighted draw then orders what remains.
//
// Caller holds p.mu.
func (p *Pool) candidatesLocked(model string, now time.Time) []*entry {
	top := PriorityMin
	found := false
	for _, e := range p.byUID {
		if !p.healthyForModel(e, now, model) {
			continue
		}
		if !found || e.priority > top {
			top = e.priority
			found = true
		}
	}
	if !found {
		return nil
	}

	band := make([]*entry, 0, len(p.byUID))
	for _, e := range p.byUID {
		if e.priority == top && p.healthyForModel(e, now, model) {
			band = append(band, e)
		}
	}

	if p.opts.PreferExpiring {
		urgent := make([]*entry, 0, len(band))
		for _, e := range band {
			if p.expiringLocked(e) {
				urgent = append(urgent, e)
			}
		}
		if len(urgent) > 0 {
			band = urgent
		}
	}

	floor := p.opts.CreditFloor
	gap := p.opts.MinPickGap
	cands := make([]*entry, 0, len(band))
	for _, e := range band {
		if floor > 0 && e.credits < floor {
			continue
		}
		// Anti-thundering-herd: skip accounts picked microseconds ago.
		if gap > 0 && !e.lastUsed.IsZero() && now.Sub(e.lastUsed) < gap {
			continue
		}
		cands = append(cands, e)
	}
	if len(cands) == 0 {
		// Second pass without the two preferences, so a small band with a
		// tight gap or a uniform low balance still serves.
		cands = band
	}
	return cands
}

// withinExpiry reports whether a projected days-to-zero falls inside the
// warning horizon. A zero horizon means the warning, and therefore the
// preference, is off.
func (p *Pool) withinExpiry(days float64) bool {
	return p.opts.ExpiryWarnDays > 0 && days > 0 && days <= float64(p.opts.ExpiryWarnDays)
}

// expiringLocked reports whether one account is inside the warning horizon.
// The projection needs two samples; without them it returns false instead of
// guessing from a single balance.
func (p *Pool) expiringLocked(e *entry) bool {
	_, days := trendOf(e.samples)
	return p.withinExpiry(days)
}

// pinnedLocked returns the bound account when the binding is still valid and
// the account can serve this model. Expired or unusable bindings are dropped.
func (p *Pool) pinnedLocked(conversationID, model string, now time.Time) *entry {
	if !p.opts.SessionAffinity || conversationID == "" {
		return nil
	}
	b, ok := p.affinity[conversationID]
	if !ok {
		return nil
	}
	if now.After(b.until) {
		delete(p.affinity, conversationID)
		return nil
	}
	e, ok := p.byUID[b.uid]
	if !ok || !p.healthyForModel(e, now, model) {
		delete(p.affinity, conversationID)
		return nil
	}
	return e
}

// bindLocked pins (or refreshes) a conversation to an account.
func (p *Pool) bindLocked(conversationID, uid string, now time.Time) {
	if !p.opts.SessionAffinity || conversationID == "" {
		return
	}
	ttl := p.opts.AffinityTTL
	if ttl <= 0 {
		ttl = affinityTTL
	}
	// Cheap garbage collection: a conversation that never comes back should
	// not keep its binding forever, and nothing else sweeps this map.
	if len(p.affinity) > 4096 {
		for id, b := range p.affinity {
			if now.After(b.until) {
				delete(p.affinity, id)
			}
		}
	}
	p.affinity[conversationID] = binding{uid: uid, until: now.Add(ttl)}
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

func (p *Pool) release(conversationID, uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok && e.inFlight > 0 {
		e.inFlight--
	}
	// A served turn pushes the binding forward: an active conversation stays
	// pinned, an abandoned one expires on its own.
	p.bindLocked(conversationID, uid, p.now())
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

// SetCredits records the balance seen for an account and keeps a sample so the
// burn rate, and therefore the projected exhaustion, can be reported.
func (p *Pool) SetCredits(uid string, credits int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return
	}
	e.credits = credits
	now := p.now()
	if n := len(e.samples); n > 0 && e.samples[n-1].credits == credits {
		// Unchanged balance: refresh the timestamp of the last sample instead
		// of growing the ring with identical points.
		e.samples[n-1].at = now
		return
	}
	e.samples = append(e.samples, creditSample{at: now, credits: credits})
	if len(e.samples) > maxCreditSamples {
		e.samples = e.samples[len(e.samples)-maxCreditSamples:]
	}
}

// Trend projects when an account's balance runs out.
//
// The upstream returns a balance and no expiry date, so "expiring" cannot be
// read from it directly. What can be measured is how fast the balance falls:
// the burn rate between the oldest and newest sample. daysLeft is 0 when the
// rate is not negative (nothing is being spent) and +Inf is not representable
// in JSON, so callers should treat daysLeft<=0 as "no projection".
func (p *Pool) Trend(uid string) (burnPerDay, daysLeft float64) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	e, ok := p.byUID[uid]
	if !ok {
		return 0, 0
	}
	return trendOf(e.samples)
}

func trendOf(samples []creditSample) (burnPerDay, daysLeft float64) {
	if len(samples) < 2 {
		return 0, 0
	}
	first, last := samples[0], samples[len(samples)-1]
	span := last.at.Sub(first.at).Hours()
	if span < 0.5 { // too short to mean anything
		return 0, 0
	}
	drop := float64(first.credits - last.credits)
	if drop <= 0 {
		return 0, 0
	}
	burnPerDay = drop / (span / 24)
	if burnPerDay <= 0 {
		return 0, 0
	}
	return burnPerDay, float64(last.credits) / burnPerDay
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
