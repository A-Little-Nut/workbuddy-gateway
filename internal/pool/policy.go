package pool

import (
	"time"

	"git.nite07.com/nite/workbuddy-gateway/internal/upstream"
)

// authFailureLimit is how many consecutive auth rejections an account may hit
// before it is disabled. A single 401 is usually a token rotation race, and
// disabling on it means a permanent manual fix for a transient condition.
const authFailureLimit = 3

// modelBlockWindow is how long one account is skipped for one model after the
// upstream says the model is unavailable there.
const modelBlockWindow = 6 * time.Hour

// ApplyUpstreamError records an upstream failure and reports whether the request
// should be retried on another account. The policy lives here, next to the state
// it mutates, so that configuration actually reaches it.
func (p *Pool) ApplyUpstreamError(uid string, kind upstream.ErrKind, retryAfter time.Duration, model string) (time.Duration, bool) {
	now := p.now()
	soft := p.opts.SoftCooldown
	if soft <= 0 {
		soft = 10 * time.Minute
	}
	softMax := p.opts.SoftCooldownMax
	if softMax <= 0 {
		softMax = time.Hour
	}
	hard := p.opts.HardCooldown
	if hard <= 0 {
		hard = 6 * time.Hour
	}
	switch kind {
	case upstream.ErrHardCredit:
		// Credits refill on the upstream's day boundary, so wait for 04:00; the
		// configured hard cooldown is the floor when the reset is close.
		d := untilNextHour(now, 4)
		if hard > 0 && d < hard {
			d = hard
		}
		p.Fail(uid, d, "hard credit exhausted")
		return d, true
	case upstream.ErrSoftRate:
		d := retryAfter
		if d <= 0 {
			d = soft
		}
		// Repeated throttling on the same account backs off exponentially and
		// never exceeds the configured ceiling, however large Retry-After is.
		d = p.escalateSoft(uid, d, softMax)
		p.Fail(uid, d, "rate limited")
		return d, true
	case upstream.ErrWafBlock:
		d := retryAfter
		if d <= 0 {
			d = 5 * time.Minute
		}
		p.Fail(uid, d, "waf block")
		return d, true
	case upstream.ErrNotFound:
		// classify.go is explicit that a 404 must not accumulate error counts;
		// parking the account is enough, the breaker stays out of it.
		p.CooldownOnly(uid, time.Minute, "upstream 404")
		return time.Minute, true
	case upstream.ErrServer:
		// Server faults feed the breaker rather than a flat cooldown: a burst of
		// 5xx is a property of the moment, not of the account.
		d := p.opts.BreakerCooldown
		if d <= 0 {
			d = time.Minute
		}
		p.Fail(uid, d, "upstream 5xx")
		return d, true
	case upstream.ErrAccountFault:
		d := 30 * time.Minute
		if d > hard {
			d = hard
		}
		p.Fail(uid, d, "account fault")
		return d, true
	case upstream.ErrSessionDead, upstream.ErrAuthRejected:
		// Both are 401-shaped. One of them is often a rotation race, so they
		// share the counter and only repeated failures disable the account.
		if p.NoteAuthFailure(uid) {
			p.Disable(uid, false, kind.String())
		}
		return 0, true
	case upstream.ErrModelBlocked:
		p.BlockModel(uid, model, modelBlockWindow)
		return modelBlockWindow, true
	case upstream.ErrUpstreamQueue:
		// The account is fine; the queue is upstream's. Hand the 429 to the
		// client instead of punishing an account.
		return 0, false
	case upstream.ErrFallbackModelMissing:
		// Another account may not need the fallback at all.
		return 0, true
	default:
		return 0, false
	}
}

// escalateSoft multiplies the base cooldown by the account's current failure
// streak and clamps it to max.
func (p *Pool) escalateSoft(uid string, base, max time.Duration) time.Duration {
	p.mu.RLock()
	defer p.mu.RUnlock()
	streak := 0
	if e, ok := p.byUID[uid]; ok {
		streak = e.consecutiveErrs
	}
	if streak > 3 {
		streak = 3
	}
	d := base << streak
	if d <= 0 || d > max {
		d = max
	}
	return d
}

// NoteAuthFailure counts a rejected credential and reports whether the account
// should now be disabled.
func (p *Pool) NoteAuthFailure(uid string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return false
	}
	e.authFails++
	return e.authFails >= authFailureLimit
}

// BlockModel skips this account for one model until the window expires.
func (p *Pool) BlockModel(uid, model string, d time.Duration) {
	if model == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return
	}
	if e.modelBlocked == nil {
		e.modelBlocked = map[string]time.Time{}
	}
	e.modelBlocked[model] = p.now().Add(d)
}

// ModelBlocked reports whether the account is currently skipped for the model.
func (p *Pool) ModelBlocked(uid, model string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	e, ok := p.byUID[uid]
	if !ok {
		return false
	}
	until, ok := e.modelBlocked[model]
	return ok && p.now().Before(until)
}

func untilNextHour(now time.Time, hour int) time.Duration {
	next := time.Date(now.Year(), now.Month(), now.Day(), hour, 0, 0, 0, now.Location())
	if !next.After(now) {
		next = next.AddDate(0, 0, 1)
	}
	return next.Sub(now)
}
