package pool

import (
	"math"
	"sort"
	"time"
)

// Status is one row of the account table shown in the UI and /status.
type Status struct {
	UID            string        `json:"uid"`
	Nickname       string        `json:"nickname"`
	Realm          string        `json:"realm"`
	Credits        int64         `json:"credits"`
	Priority       int           `json:"priority"`
	Cooling        bool          `json:"cooling"`
	CoolRemaining  time.Duration `json:"cool_remaining"`
	Reason         string        `json:"reason,omitempty"`
	Disabled       bool          `json:"disabled"`
	ManualDisabled bool          `json:"manual_disabled"`
	InFlight       int           `json:"in_flight"`
	Success        int64         `json:"success"`
	Errors         int64         `json:"errors"`
	ExpiresAt      int64         `json:"expires_at"`
	// BurnPerDay and DaysLeft project when the balance runs out. The upstream
	// publishes no expiry date, so this is measured from the observed drain.
	BurnPerDay float64 `json:"burn_per_day,omitempty"`
	DaysLeft   float64 `json:"days_left,omitempty"`
	// Expiring marks an account whose projection falls inside the warning
	// horizon configured as pool.expiry_warn_days.
	Expiring bool `json:"expiring,omitempty"`
}

// Counts summarises the pool for /healthz and the UI header.
type Counts struct {
	Total     int
	Ready     int
	Cooling   int
	Disabled  int
	Saturated int
	InFlight  int
}

// Snapshot returns every account ordered by UID.
func (p *Pool) Snapshot() []Status {
	p.mu.RLock()
	defer p.mu.RUnlock()
	now := p.now()
	out := make([]Status, 0, len(p.byUID))
	for uid, e := range p.byUID {
		st := Status{
			UID:            uid,
			Nickname:       e.account.NicknameValue(),
			Realm:          e.account.Realm(),
			Credits:        e.credits,
			Priority:       e.priority,
			Disabled:       e.disabled,
			ManualDisabled: e.manualDisabled,
			InFlight:       e.inFlight,
			Success:        e.success,
			Errors:         e.errors,
			ExpiresAt:      e.account.ExpiresAtValue(),
		}
		until := e.coolingUntil
		if e.breakerUntil.After(until) {
			until = e.breakerUntil
		}
		burn, days := trendOf(e.samples)
		if burn > 0 && days > 0 {
			st.BurnPerDay = math.Round(burn*10) / 10
			st.DaysLeft = math.Round(days*10) / 10
			if warn := p.opts.ExpiryWarnDays; warn > 0 && days <= float64(warn) {
				st.Expiring = true
			}
		}
		if now.Before(until) {
			st.Cooling = true
			st.CoolRemaining = until.Sub(now).Round(time.Second)
		}
		if st.Cooling || st.Disabled || st.ManualDisabled {
			st.Reason = e.reason
		}
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UID < out[j].UID })
	return out
}

// Counts aggregates the pool state.
func (p *Pool) Counts() Counts {
	p.mu.RLock()
	defer p.mu.RUnlock()
	now := p.now()
	var c Counts
	for _, e := range p.byUID {
		c.Total++
		c.InFlight += e.inFlight
		switch {
		case e.disabled || e.manualDisabled:
			c.Disabled++
		case now.Before(e.coolingUntil) || now.Before(e.breakerUntil):
			c.Cooling++
		case p.healthy(e, now):
			c.Ready++
		default:
			// Saturated: in flight up to the limit, not cooling and not
			// disabled. Counted so the four numbers still add up.
			c.Saturated++
		}
	}
	return c
}
