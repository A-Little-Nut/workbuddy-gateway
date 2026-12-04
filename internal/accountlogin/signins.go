package accountlogin

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"
)

// Status is where one browser sign-in stands. A sign-in starts pending and
// moves exactly once to a terminal status; after that the answer is frozen for
// the retention window.
type Status string

const (
	// StatusPending means the browser side has not finished yet.
	StatusPending Status = "pending"
	// StatusAdded means the token arrived and the credential file is on disk.
	StatusAdded Status = "added"
	// StatusFailed means the sign-in broke: upstream error, or the credential
	// could not be written.
	StatusFailed Status = "failed"
	// StatusExpired means nobody finished the sign-in in time, or the state is
	// unknown to this process (restart, stale tab, truncated URL).
	StatusExpired Status = "expired"
)

// ErrExpired is the cause a sign-in ends with when it timed out.
var ErrExpired = errors.New("sign-in expired")

// Defaults for a sign-in registry. Kept as constants so the tests and the UI
// agree on one number each.
const (
	// DefaultInterval is how often the poll loop asks upstream.
	DefaultInterval = 2 * time.Second
	// DefaultTimeout bounds how long a sign-in may stay pending.
	DefaultTimeout = 15 * time.Minute
	// DefaultKeep is how long a terminal answer stays queryable. The status
	// endpoint must keep answering for at least ten minutes: a dialog that was
	// hidden behind another tab must still see "added" when it comes back.
	DefaultKeep = 10 * time.Minute
)

// Snapshot is one immutable answer about a state. The status endpoint renders
// it; two reads within the retention window are identical.
type Snapshot struct {
	State   string
	Realm   string
	AuthURL string
	Status  Status
	// UID and File describe a completed sign-in.
	UID  string
	File string
	// Reason explains a failed or expired outcome. It is technical text: the
	// UI adds its own wording around it.
	Reason string

	Started  time.Time
	Finished time.Time
}

// Known reports whether this process has ever seen the state. An unknown state
// and an expired one are both StatusExpired — the difference only matters for
// the fallback page, which keeps an expired sign-in on screen but sends an
// unknown one back to a fresh form.
func (s Snapshot) Known() bool { return !s.Started.IsZero() }

// PollFunc asks upstream once whether the browser side finished. It returns
// ErrPending while the sign-in is still waiting.
type PollFunc func(ctx context.Context, realm, state string) (Result, error)

// SaveFunc writes a completed sign-in's credentials and returns the file path.
type SaveFunc func(Result) (string, error)

// SavedFunc runs after a credential file was written, before the state is
// published as added. The UI uses it to sync its account pool, so the answer
// "added" is never served before the account is visible.
type SavedFunc func(Result, string)

// SignInsOptions configures a SignIns registry.
type SignInsOptions struct {
	// Poll and Save are required for a live sign-in; with Poll nil the registry
	// only tracks states (useful when the login service is not wired).
	Poll PollFunc
	Save SaveFunc
	// OnSaved, when set, runs between the credential write and the terminal
	// "added" answer.
	OnSaved SavedFunc
	// Interval, Timeout and Keep default to the Default* constants.
	Interval time.Duration
	Timeout  time.Duration
	Keep     time.Duration
	// Now is the clock; tests replace it.
	Now func() time.Time
	// Logf receives the login log lines; tests can silence it.
	Logf func(format string, args ...any)
}

// SignIns is the state machine behind /ui/accounts/new/{state}/status. It owns
// the whole sign-in lifecycle so the HTTP layer only renders answers:
//
//	pending ──Poll returns a token + Save succeeds──→ added
//	        ├─Poll fails three times in a row──────→ failed
//	        ├─Timeout elapses──────────────────────→ expired
//	        └─Snapshot of an unknown/old state─────→ expired
//
// Guarantees:
//   - one poll loop per state: Begin is idempotent, a repeat returns the
//     existing entry instead of starting a second goroutine;
//   - Save runs at most once per state, from the poll loop's single terminal
//     write, and a status read never writes;
//   - the first terminal write wins; later writes and reads return it
//     unchanged for Keep after Finished.
//
// The registry is in memory only: a restart forgets every sign-in, and a query
// for one then answers expired. That is deliberate — persisting a pending
// sign-in would outlive the upstream state it polls.
type SignIns struct {
	poll     PollFunc
	save     SaveFunc
	onSaved  SavedFunc
	interval time.Duration
	timeout  time.Duration
	keep     time.Duration
	now      func() time.Time
	logf     func(format string, args ...any)

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu      sync.Mutex
	entries map[string]*signIn
	closed  bool
}

// signIn is one tracked state. Every field is guarded by SignIns.mu.
type signIn struct {
	state   string
	realm   string
	authURL string
	started time.Time

	status   Status
	uid      string
	file     string
	reason   string
	finished time.Time
	// saving is true while the one Save call for this state is in flight, so a
	// second Finish cannot start a second write.
	saving bool
}

// NewSignIns builds a registry. The caller owns its lifetime and must Close it
// to stop the poll loops.
func NewSignIns(o SignInsOptions) *SignIns {
	r := &SignIns{
		poll:     o.Poll,
		save:     o.Save,
		onSaved:  o.OnSaved,
		interval: o.Interval,
		timeout:  o.Timeout,
		keep:     o.Keep,
		now:      o.Now,
		logf:     o.Logf,
		entries:  make(map[string]*signIn),
	}
	if r.interval <= 0 {
		r.interval = DefaultInterval
	}
	if r.timeout <= 0 {
		r.timeout = DefaultTimeout
	}
	if r.keep <= 0 {
		r.keep = DefaultKeep
	}
	if r.now == nil {
		r.now = time.Now
	}
	if r.logf == nil {
		r.logf = log.Printf
	}
	r.ctx, r.cancel = context.WithCancel(context.Background())
	return r
}

// Keep is the retention window a terminal answer stays readable for.
func (r *SignIns) Keep() time.Duration { return r.keep }

// Begin registers state and, when it is new and a Poll is configured, starts
// its one poll loop. Calling it again with the same state — a double submit, a
// second tab, a retried POST — returns the existing snapshot and starts
// nothing.
func (r *SignIns) Begin(state, realm, authURL string) Snapshot {
	r.mu.Lock()
	r.pruneLocked()
	if e, ok := r.entries[state]; ok {
		snap := e.snapshot()
		r.mu.Unlock()
		return snap
	}
	if r.closed {
		r.mu.Unlock()
		return Snapshot{State: state, Realm: realm, AuthURL: authURL,
			Status: StatusExpired, Reason: "registry closed"}
	}
	e := &signIn{state: state, realm: realm, authURL: authURL,
		started: r.now(), status: StatusPending}
	r.entries[state] = e
	start := r.poll != nil
	if start {
		r.wg.Add(1)
	}
	snap := e.snapshot()
	r.mu.Unlock()

	if !start {
		return snap
	}
	// "start" is the upstream state call (see Service.Start); this line is the
	// server-side watcher it arms, so the two never share a keyword.
	r.logf("INFO: [login] watch state=%s realm=%s interval=%s timeout=%s keep=%s",
		ShortState(state), realm, r.interval, r.timeout, r.keep)
	go func() {
		defer r.wg.Done()
		r.watch(e)
	}()
	return snap
}

// Finish records the terminal answer for state. The first call decides: it
// writes the credential through Save when res is a completed sign-in, and
// later calls — concurrent or not — return the recorded answer without touching
// the file again.
func (r *SignIns) Finish(state string, res Result, cause error) Snapshot {
	r.mu.Lock()
	e, ok := r.entries[state]
	if !ok {
		r.mu.Unlock()
		return Snapshot{State: state, Status: StatusExpired, Reason: "unknown state"}
	}
	if e.status != StatusPending || e.saving {
		snap := e.snapshot()
		r.mu.Unlock()
		return snap
	}
	if cause != nil {
		now := r.now()
		if errors.Is(cause, ErrExpired) {
			e.finish(now, StatusExpired, "", "", "timeout")
		} else {
			e.finish(now, StatusFailed, "", "", cause.Error())
		}
		snap := e.snapshot()
		r.mu.Unlock()
		r.logFinished(snap)
		return snap
	}
	// The credential is written exactly once: saving marks the entry before the
	// lock is dropped, so a second Finish falls through to the branch above.
	e.saving = true
	r.mu.Unlock()

	var (
		path string
		err  error
	)
	if r.save != nil {
		path, err = r.save(res)
	} else {
		err = errors.New("no credential writer configured")
	}
	if err == nil && r.onSaved != nil {
		// Publishing the pool entry is part of "added": doing it before the
		// terminal write means a status read can never name an account the
		// table does not have yet.
		r.onSaved(res, path)
	}

	r.mu.Lock()
	e.saving = false
	now := r.now()
	if err != nil {
		e.finish(now, StatusFailed, "", "", fmt.Sprintf("save credential: %v", err))
	} else {
		e.finish(now, StatusAdded, res.UID, path, "")
	}
	snap := e.snapshot()
	r.mu.Unlock()
	r.logFinished(snap)
	return snap
}

// Snapshot answers what a state means right now: pending, the terminal answer,
// or expired when this process never saw the state or its answer aged out of
// the retention window. An unknown state is never reported as a failure — the
// operator cannot act on "failed", only on "start again".
func (r *SignIns) Snapshot(state string) Snapshot {
	r.mu.Lock()
	r.pruneLocked()
	e, ok := r.entries[state]
	if !ok {
		r.mu.Unlock()
		r.logf("INFO: [login] expired state=%s reason=unknown", ShortState(state))
		return Snapshot{State: state, Status: StatusExpired, Reason: "unknown state"}
	}
	// A pending sign-in past its deadline is expired even if the poll loop has
	// not ticked yet: the page must not keep waiting for a state the server has
	// already given up on. Recording it here makes the answer stable.
	if e.status == StatusPending && !r.now().Before(e.started.Add(r.timeout)) {
		e.finish(r.now(), StatusExpired, "", "", "timeout")
	}
	snap := e.snapshot()
	r.mu.Unlock()
	return snap
}

// Close stops every poll loop and waits for them. The in-flight Poll gets a
// short grace period; a stuck upstream call must not hold shutdown.
func (r *SignIns) Close() {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	r.mu.Unlock()

	r.cancel()
	done := make(chan struct{})
	go func() {
		r.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(closeGrace):
		log.Printf("WARN: [login] poll loops still running after %s", closeGrace)
	}
}

// closeGrace bounds how long Close waits for an in-flight upstream call.
const closeGrace = 3 * time.Second

// watch drives one sign-in to its terminal answer.
func (r *SignIns) watch(e *signIn) {
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()
	deadline := e.started.Add(r.timeout)
	failures := 0
	for {
		select {
		case <-r.ctx.Done():
			return
		case <-ticker.C:
		}
		if !r.now().Before(deadline) {
			r.logf("WARN: [login] timeout state=%s after=%s realm=%s",
				ShortState(e.state), r.timeout, e.realm)
			r.Finish(e.state, Result{}, ErrExpired)
			return
		}
		res, err := r.poll(r.ctx, e.realm, e.state)
		switch {
		case errors.Is(err, ErrPending):
			failures = 0
		case err != nil:
			failures++
			// One network blip must not throw away an approved sign-in; three
			// hard failures in a row means upstream is not answering this state.
			if failures < 3 {
				continue
			}
			r.Finish(e.state, Result{}, err)
			return
		default:
			r.Finish(e.state, res, nil)
			return
		}
	}
}

// logFinished emits the one line each terminal transition earns.
func (r *SignIns) logFinished(s Snapshot) {
	switch s.Status {
	case StatusAdded:
		r.logf("INFO: [login] saved state=%s uid=%s realm=%s file=%s",
			ShortState(s.State), s.UID, s.Realm, s.File)
	case StatusFailed:
		r.logf("WARN: [login] failed state=%s realm=%s reason=%q",
			ShortState(s.State), s.Realm, s.Reason)
	case StatusExpired:
		r.logf("INFO: [login] expired state=%s realm=%s reason=%s",
			ShortState(s.State), s.Realm, s.Reason)
	}
}

// pruneLocked drops entries whose answer can no longer be served: terminal ones
// past the retention window, pending ones that outlived timeout plus retention
// (a loop that was cancelled at shutdown leaves those behind).
func (r *SignIns) pruneLocked() {
	now := r.now()
	for state, e := range r.entries {
		switch {
		case e.status != StatusPending && e.saving:
			// mid-write, keep it
		case e.status != StatusPending:
			// The window is inclusive: exactly Keep after the terminal write the
			// answer is still there, one tick later it is gone.
			if now.After(e.finished.Add(r.keep)) {
				delete(r.entries, state)
			}
		case now.After(e.started.Add(r.timeout + r.keep)):
			delete(r.entries, state)
		}
	}
}

// finish moves a pending entry to its terminal status. The guard keeps the
// first terminal write: a late timeout cannot overwrite an added answer.
func (e *signIn) finish(now time.Time, status Status, uid, file, reason string) {
	if e.status != StatusPending {
		return
	}
	e.status = status
	e.uid = uid
	e.file = file
	e.reason = reason
	e.finished = now
}

// snapshot copies the entry; callers hold SignIns.mu.
func (e *signIn) snapshot() Snapshot {
	return Snapshot{
		State: e.state, Realm: e.realm, AuthURL: e.authURL,
		Status: e.status, UID: e.uid, File: e.file, Reason: e.reason,
		Started: e.started, Finished: e.finished,
	}
}
