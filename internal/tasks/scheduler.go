// Package tasks schedules the JavaScript task scripts and gives them the host
// calls they need. Protocol work stays in Go; the scripts decide what to run
// and in which order.
package tasks

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"time"

	"git.nite07.com/nite/workbuddy-gateway/internal/auth"
	"git.nite07.com/nite/workbuddy-gateway/internal/pool"
	"git.nite07.com/nite/workbuddy-gateway/internal/store"
	"git.nite07.com/nite/workbuddy-gateway/internal/taskjs"
	"git.nite07.com/nite/workbuddy-gateway/internal/upstream"
)

// Stagger is the largest offset a scheduled slot can carry. It is a fixed
// constant rather than a configuration key: there is no jitter setting in the
// config, and the offset is derived from the date so it survives a restart.
const Stagger = 15 * time.Minute

// Options wires the scheduler.
type Options struct {
	Dir      string
	AuthDir  string
	Hours    map[string][]int
	Pool     *pool.Pool
	Upstream *upstream.Client
	// Store receives one run record per account per execution. A nil store
	// means "record nothing": tests and a deployment without the admin UI's
	// data directory still run tasks, they just leave no history.
	Store *store.Store
	// AccountGap spaces accounts out so a batch does not look like a burst.
	AccountGap time.Duration
	Now        func() time.Time
}

// Scheduler runs one script per task kind at the configured local hours.
type Scheduler struct {
	opts Options
	rt   *taskjs.Runtime
}

// New builds a scheduler.
func New(opts Options) *Scheduler {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.AccountGap <= 0 {
		opts.AccountGap = 3 * time.Second
	}
	return &Scheduler{
		opts: opts,
		rt:   taskjs.New(taskjs.Deps{Logf: func(f string, a ...any) { log.Printf(f, a...) }}),
	}
}

// Run blocks until ctx is cancelled, firing tasks at their hours.
func (s *Scheduler) Run(ctx context.Context) {
	if len(s.opts.Hours) == 0 {
		return
	}
	for {
		kind, at := s.next()
		wait := time.Until(at)
		if wait < 0 {
			wait = 0
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
			s.fire(ctx, kind)
		}
	}
}

// next returns the closest upcoming (task, time) pair.
func (s *Scheduler) next() (string, time.Time) {
	now := s.opts.Now()
	bestKind, bestAt := "", time.Time{}
	kinds := make([]string, 0, len(s.opts.Hours))
	for k := range s.opts.Hours {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	for _, kind := range kinds {
		for _, hour := range s.opts.Hours[kind] {
			at := s.slot(now, hour, kind)
			if at.Before(now) {
				// AddDate, not Add(24h): across a DST change a day is not 24
				// hours, and the slot would land on the wrong calendar day.
				at = s.slot(now.AddDate(0, 0, 1), hour, kind)
			}
			if bestAt.IsZero() || at.Before(bestAt) {
				bestKind, bestAt = kind, at
			}
		}
	}
	return bestKind, bestAt
}

// slot is the exact instant for one task on one day. The offset is derived from
// the date and task name, so it is stable across restarts and differs per day
// without keeping mutable state.
func (s *Scheduler) slot(day time.Time, hour int, kind string) time.Time {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%d", kind, day.Format("2006-01-02"), hour)))
	offset := int(binary.BigEndian.Uint32(sum[:4]) % uint32(Stagger/time.Second))
	return time.Date(day.Year(), day.Month(), day.Day(), hour, 0, 0, 0, day.Location()).
		Add(time.Duration(offset) * time.Second)
}

// Hours returns the configured local hours for kind, ascending. An empty
// result means the kind is not on the timer, which does not stop a manual run.
func (s *Scheduler) Hours(kind string) []int {
	hours := append([]int(nil), s.opts.Hours[kind]...)
	sort.Ints(hours)
	return hours
}

// Summary is the outcome of running one task kind across the account list.
type Summary struct {
	Kind     string
	Accounts int
	OK       int
	Failed   int
}

// RunKind runs one kind once for every eligible account and records each
// outcome. It is the same path a scheduled hour takes; the only difference is
// that it does not space accounts out, because a manual run is one operator
// action rather than a background batch. A missing script is an error, so the
// caller can say why nothing ran.
func (s *Scheduler) RunKind(ctx context.Context, kind string) (Summary, error) {
	sum := Summary{Kind: kind}
	src, err := os.ReadFile(filepath.Join(s.opts.Dir, kind+".js"))
	if err != nil {
		return sum, fmt.Errorf("read %s script: %w", kind, err)
	}
	accounts, _ := auth.LoadDir(s.opts.AuthDir)
	for _, acct := range accounts {
		if acct.SkipTasks {
			continue
		}
		if err := ctx.Err(); err != nil {
			return sum, err
		}
		sum.Accounts++
		run, err := s.runAccount(ctx, kind, string(src), acct)
		if err != nil {
			log.Printf("WARN: [tasks] %s uid=%s: %v", kind, acct.UID, err)
		}
		if run.OK {
			sum.OK++
		} else {
			sum.Failed++
		}
	}
	return sum, nil
}

func (s *Scheduler) fire(ctx context.Context, kind string) {
	src, err := os.ReadFile(filepath.Join(s.opts.Dir, kind+".js"))
	if err != nil {
		log.Printf("WARN: [tasks] %s: %v", kind, err)
		return
	}
	accounts, _ := auth.LoadDir(s.opts.AuthDir)
	for _, acct := range accounts {
		if acct.SkipTasks {
			continue
		}
		select {
		case <-ctx.Done():
			return
		default:
		}
		if _, err := s.runAccount(ctx, kind, string(src), acct); err != nil {
			log.Printf("WARN: [tasks] %s uid=%s: %v", kind, acct.UID, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(s.opts.AccountGap):
		}
	}
}

// runOutcome is what the host bindings observed while one script ran. The
// script's return value is not trusted for bookkeeping: a task may return
// anything, and the run record still has to say whether the calls it made
// actually succeeded. A nil outcome is valid and simply records nothing.
type runOutcome struct {
	at       time.Time
	delta    int64
	hasDelta bool
	failure  string
}

// fail keeps the first failure of a run: the first error explains the outcome,
// and the calls after it are usually consequences.
func (o *runOutcome) fail(msg string) {
	if o == nil || o.failure != "" {
		return
	}
	o.failure = msg
}

// noteDelta records the credit change a check-in observed. It is only called
// when both readings are real, so an unknown balance never turns into a
// fabricated reward. The first reading wins: a script that checks in twice
// would otherwise overwrite the reward with a zero second delta.
func (o *runOutcome) noteDelta(delta int64) {
	if o == nil || o.hasDelta {
		return
	}
	o.delta, o.hasDelta = delta, true
}

// runAccount executes the script for one account, appends the run record and
// returns that record. The error is the script-level failure; the record is
// also false when a host call reported a failure the script handled itself.
func (s *Scheduler) runAccount(ctx context.Context, kind, src string, acct *auth.Account) (store.Run, error) {
	out := &runOutcome{at: s.opts.Now()}
	start := time.Now()
	_, err := s.runOne(ctx, kind, src, acct, out)
	detail := out.failure
	if err != nil {
		detail = err.Error()
	}
	run := store.Run{
		At:      out.at,
		Task:    kind,
		Account: acct.UID,
		OK:      err == nil && out.failure == "",
		Elapsed: time.Since(start).Milliseconds(),
		Detail:  detail,
		Delta:   out.delta,
	}
	s.record(run)
	return run, err
}

// record appends one run to the store. One append per account keeps the rows
// that already landed when a crash cuts a batch short; the file is small
// enough (store keeps 500 records) that the rewrite cost does not matter.
// Without a store there is nothing to write, and a failed write is logged
// rather than returned: the task already ran, so a broken history must not
// stop the scheduler.
func (s *Scheduler) record(run store.Run) {
	if s.opts.Store == nil {
		return
	}
	if err := s.opts.Store.AppendRuns([]store.Run{run}); err != nil {
		log.Printf("WARN: [tasks] record %s uid=%s: %v", run.Task, run.Account, err)
	}
}

// balance returns the pool's last known balance for uid. A zero balance is the
// pool's "unknown" state (nothing ever set it), so it never anchors a delta.
func (s *Scheduler) balance(uid string) (int64, bool) {
	if s.opts.Pool == nil {
		return 0, false
	}
	for _, st := range s.opts.Pool.Snapshot() {
		if st.UID == uid {
			return st.Credits, st.Credits > 0
		}
	}
	return 0, false
}

func (s *Scheduler) runOne(ctx context.Context, kind, src string, acct *auth.Account, out *runOutcome) (any, error) {
	input := map[string]any{
		"account": map[string]any{
			"uid":      acct.UID,
			"nickname": acct.Nickname,
			"realm":    acct.Realm(),
		},
		// Host calls close over this account: the scripts never handle tokens.
		"checkin": func() map[string]any {
			before, known := s.balance(acct.UID)
			if !known {
				// A pool that has never sampled this account cannot anchor the
				// delta; ask upstream once so a check-in still reports what it
				// earned instead of an empty cell.
				if c, cerr := s.opts.Upstream.Credits(acct); cerr == nil && c > 0 {
					before, known = c, true
				}
			}
			err := s.opts.Upstream.DailyCheckin(acct)
			if err != nil && upstream.IsCheckinInactive(err) {
				msg := "签到活动未开启或已过期"
				out.fail(msg)
				return map[string]any{"ok": false, "inactive": true, "message": msg}
			}
			if err != nil && !upstream.IsAlreadyCheckin(err) {
				out.fail(err.Error())
				return map[string]any{"ok": false, "message": err.Error()}
			}
			already := err != nil
			if credits, cerr := s.opts.Upstream.Credits(acct); cerr == nil {
				if s.opts.Pool != nil {
					s.opts.Pool.SetCredits(acct.UID, credits)
				}
				if known {
					out.noteDelta(credits - before)
				}
			}
			return map[string]any{"ok": true, "already": already}
		},
		"refresh": func() map[string]any {
			if err := s.opts.Upstream.RefreshToken(acct); err != nil {
				out.fail(err.Error())
				return map[string]any{"ok": false, "message": err.Error()}
			}
			if err := acct.Save(); err != nil {
				out.fail("token rotated but not saved: " + err.Error())
				return map[string]any{"ok": true, "message": "token rotated but not saved: " + err.Error()}
			}
			return map[string]any{"ok": true}
		},
		"credits": func() int64 {
			c, err := s.opts.Upstream.Credits(acct)
			if err != nil {
				return -1
			}
			if s.opts.Pool != nil {
				s.opts.Pool.SetCredits(acct.UID, c)
			}
			return c
		},
		"activity": func() map[string]any {
			conv := "wb2api-" + fmt.Sprint(time.Now().UnixMilli())
			if err := s.opts.Upstream.ReportChatActivity(acct, conv, ""); err != nil {
				out.fail(err.Error())
				return map[string]any{"ok": false, "message": err.Error()}
			}
			return map[string]any{"ok": true}
		},
		"sleep": func(ms int) { time.Sleep(time.Duration(ms) * time.Millisecond) },
	}
	return s.rt.RunBindings(ctx, kind, src, input, input)
}
