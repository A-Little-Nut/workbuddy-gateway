package webui

import (
	"context"
	"log"
	"time"

	"git.nite07.com/nite/workbuddy-gateway/internal/store"
)

// creditSampleInterval is the production cadence for balance sampling. Five
// minutes keeps a week of history inside store's per-account cap while still
// resolving a check-in (+800) from ordinary request spend.
const creditSampleInterval = 5 * time.Minute

// closeGrace bounds how long Close waits for an in-flight sample. Credits() has
// no context argument, so a slow upstream can otherwise hold shutdown open for
// the client's full timeout.
const closeGrace = 5 * time.Second

// startSampler starts the balance-sampling loop. It only runs when the server
// was given both a store and an upstream client; without those there is nothing
// to record and nothing to call.
func (s *Server) startSampler() {
	if s.opts.Store == nil || s.opts.Upstream == nil || s.opts.AuthDir == "" {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	s.sampleMu.Lock()
	s.sampleCancel = cancel
	s.sampleDone = done
	s.sampleMu.Unlock()
	go s.sampleLoop(ctx, done)
}

// sampleLoop samples immediately and then once per interval until the context
// is cancelled. The first sample is deliberate: a fresh process otherwise shows
// the "sampling has not started" empty state for five minutes.
func (s *Server) sampleLoop(ctx context.Context, done chan struct{}) {
	defer close(done)
	interval := s.opts.SampleInterval
	if interval <= 0 {
		interval = creditSampleInterval
	}
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			s.sampleOnce(ctx)
			timer.Reset(interval)
		}
	}
}

// sampleOnce records one balance reading per account and returns how many
// samples were written. Failures are logged and skipped: a single rejected
// credential must not stop the series or surface on the request path.
//
// Calls are sequential on purpose, matching refreshAllCredits: a burst of
// billing calls from one host is exactly the shape the upstream rate limiter
// looks for.
func (s *Server) sampleOnce(ctx context.Context) int {
	if s.opts.Store == nil || s.opts.Upstream == nil {
		return 0
	}
	accounts := s.loadAccounts()
	if len(accounts) == 0 {
		return 0
	}
	at := s.now()
	samples := make([]store.Sample, 0, len(accounts))
	for _, acct := range accounts {
		if ctx.Err() != nil {
			break
		}
		credits, err := s.opts.Upstream.Credits(acct)
		if err != nil {
			log.Printf("WARN: [ui] sample uid=%s: %v", acct.UID, err)
			continue
		}
		if s.opts.Pool != nil {
			s.opts.Pool.SetCredits(acct.UID, credits)
		}
		samples = append(samples, store.Sample{At: at, Account: acct.UID, Credits: credits})
	}
	if len(samples) == 0 {
		return 0
	}
	if err := s.opts.Store.AppendSamples(samples); err != nil {
		log.Printf("WARN: [ui] sample store: %v", err)
		return 0
	}
	return len(samples)
}

// Close stops the sampler and waits for the loop to exit. Safe to call more
// than once and on a server that never started sampling.
func (s *Server) Close() error {
	s.sampleMu.Lock()
	cancel, done := s.sampleCancel, s.sampleDone
	s.sampleCancel, s.sampleDone = nil, nil
	s.sampleMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(closeGrace):
			log.Printf("WARN: [ui] sampler still running after %s", closeGrace)
		}
	}
	// Sign-in poll loops: the registry cancels them and gives an in-flight Poll
	// a short grace. A poll blocked on the upstream client would otherwise keep
	// the goroutine (and its credential write) alive past shutdown.
	if s.signIns != nil {
		s.signIns.Close()
	}
	return nil
}
