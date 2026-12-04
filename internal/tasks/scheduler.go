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
	"git.nite07.com/nite/workbuddy-gateway/internal/taskjs"
	"git.nite07.com/nite/workbuddy-gateway/internal/upstream"
)

// Options wires the scheduler.
type Options struct {
	Dir      string
	AuthDir  string
	Hours    map[string][]int
	Pool     *pool.Pool
	Upstream *upstream.Client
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
	offset := int(binary.BigEndian.Uint32(sum[:4]) % (15 * 60)) // up to 15 min
	return time.Date(day.Year(), day.Month(), day.Day(), hour, 0, 0, 0, day.Location()).
		Add(time.Duration(offset) * time.Second)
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
		if _, err := s.runOne(ctx, kind, string(src), acct); err != nil {
			log.Printf("WARN: [tasks] %s uid=%s: %v", kind, acct.UID, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(s.opts.AccountGap):
		}
	}
}

func (s *Scheduler) runOne(ctx context.Context, kind, src string, acct *auth.Account) (any, error) {
	input := map[string]any{
		"account": map[string]any{
			"uid":      acct.UID,
			"nickname": acct.Nickname,
			"realm":    acct.Realm(),
		},
		// Host calls close over this account: the scripts never handle tokens.
		"checkin": func() map[string]any {
			err := s.opts.Upstream.DailyCheckin(acct)
			if err != nil && !upstream.IsAlreadyCheckin(err) {
				return map[string]any{"ok": false, "message": err.Error()}
			}
			already := err != nil
			if credits, cerr := s.opts.Upstream.Credits(acct); cerr == nil {
				s.opts.Pool.SetCredits(acct.UID, credits)
			}
			return map[string]any{"ok": true, "already": already}
		},
		"refresh": func() map[string]any {
			if err := s.opts.Upstream.RefreshToken(acct); err != nil {
				return map[string]any{"ok": false, "message": err.Error()}
			}
			if err := acct.Save(); err != nil {
				return map[string]any{"ok": true, "message": "token rotated but not saved: " + err.Error()}
			}
			return map[string]any{"ok": true}
		},
		"credits": func() int64 {
			c, err := s.opts.Upstream.Credits(acct)
			if err != nil {
				return -1
			}
			s.opts.Pool.SetCredits(acct.UID, c)
			return c
		},
		"activity": func() map[string]any {
			conv := "wb2api-" + fmt.Sprint(time.Now().UnixMilli())
			if err := s.opts.Upstream.ReportChatActivity(acct, conv, ""); err != nil {
				return map[string]any{"ok": false, "message": err.Error()}
			}
			return map[string]any{"ok": true}
		},
		"sleep": func(ms int) { time.Sleep(time.Duration(ms) * time.Millisecond) },
	}
	return s.rt.RunBindings(ctx, kind, src, input, input)
}
