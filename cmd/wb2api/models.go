package main

import (
	"context"
	"log"
	"sync/atomic"
	"time"

	"git.nite07.com/nite/workbuddy-gateway/internal/pool"
	"git.nite07.com/nite/workbuddy-gateway/internal/upstream"
)

// modelStore holds the last catalogue fetched from upstream. A failed refresh
// keeps the previous list: an empty model list breaks channel sync in new-api.
type modelStore struct {
	list      atomic.Pointer[[]upstream.ModelInfo]
	refreshCh chan struct{}
}

func newModelStore() *modelStore {
	return &modelStore{refreshCh: make(chan struct{}, 1)}
}

func (m *modelStore) requestRefresh() {
	if m == nil || m.refreshCh == nil {
		return
	}
	select {
	case m.refreshCh <- struct{}{}:
	default:
	}
}

func (m *modelStore) get() []upstream.ModelInfo {
	if p := m.list.Load(); p != nil {
		return *p
	}
	return nil
}

func (m *modelStore) set(models []upstream.ModelInfo) {
	m.list.Store(&models)
}

// refreshModels fetches the catalogue using whatever account is free, every
// interval or when an explicit refresh is requested until ctx ends.
func refreshModels(ctx context.Context, store *modelStore, p *pool.Pool, up *upstream.Client, interval time.Duration) {
	fetch := func() {
		acct, release, err := p.Acquire()
		if err != nil {
			return
		}
		defer release()
		models, err := up.FetchModels(acct)
		if err != nil {
			log.Printf("WARN: [models] refresh failed: %v", err)
			return
		}
		store.set(models)
		log.Printf("models: %d entries from upstream", len(models))
	}
	fetch()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			fetch()
		case <-store.refreshCh:
			fetch()
		}
	}
}
