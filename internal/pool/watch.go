package pool

import (
	"context"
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
		if len(errs) > 0 && onErr != nil {
			for _, err := range errs {
				onErr(err)
			}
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
