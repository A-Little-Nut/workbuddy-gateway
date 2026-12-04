package pool

import (
	"context"
	"errors"
	"time"

	"git.nite07.com/nite/workbuddy-gateway/internal/auth"
)

// Watch keeps the pool aligned with the auth directory. Polling beats fsnotify
// here: no extra dependency, and a directory with tens of files costs nothing.
// Adding an account therefore takes effect within one interval, no restart.
func (p *Pool) Watch(ctx context.Context, dir string, interval time.Duration, onErr func(error)) {
	if interval <= 0 {
		interval = 5 * time.Second
	}
	reload := func() {
		accounts, errs := auth.LoadDir(dir)
		unreadable := false
		for _, err := range errs {
			if errors.Is(err, auth.ErrDirUnreadable) {
				unreadable = true
			}
			if onErr != nil {
				onErr(err)
			}
		}
		// A transient read failure is not "all accounts were deleted": syncing
		// an empty list here wipes the pool and, on the next state save, every
		// cooldown and credit figure with it.
		if unreadable {
			return
		}
		p.Sync(accounts)
	}
	reload()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			reload()
		}
	}
}
