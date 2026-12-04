// Package store persists the time-series data rendered by the admin UI.
//
// A Store owns a directory holding three JSON files:
//
//	samples.json  credit samples, one entry per account poll
//	runs.json     task run records (checkin, activity, keepalive)
//	usage.json    per-request upstream usage, bucketed by day, model and account
//
// All three are JSON arrays and are written atomically: the payload goes to a
// temporary file in the same directory, is fsynced and then renamed over the
// target, so a crash or a concurrent reader never observes a partial file.
//
// On disk every file is ordered oldest first: samples.json groups records by
// account (lexical order) and keeps each account's points in ascending time
// order, runs.json is a single ascending timeline, usage.json is ordered by day,
// model and account. Note that Runs returns the newest records first even though
// the file stores them the other way round.
//
// The retained history is small by construction (per-account and global caps
// are enforced on every append), so a Store keeps the whole history in memory
// and rewrites the affected file when it is appended to. Usage is the one
// exception to "rewrite when appended": it is on the chat hot path, so its file
// write is debounced (see usage.go). Reads are served from memory and never
// touch the disk.
package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

const (
	samplesFile = "samples.json"
	runsFile    = "runs.json"

	// sampleRetention is how far back credit samples are kept.
	sampleRetention = 7 * 24 * time.Hour
	// maxSamplesPerAccount is 7 days of 5-minute samples.
	maxSamplesPerAccount = 2016
	// maxRuns is the number of run records kept, newest first on read.
	maxRuns = 500

	dirPerm  = 0o700
	filePerm = 0o600
)

// Sample is one credit reading for one account at one instant.
type Sample struct {
	At      time.Time `json:"at"`
	Account string    `json:"account"`
	Credits int64     `json:"credits"`
}

// Run is one completed task run.
type Run struct {
	At      time.Time `json:"at"`
	Task    string    `json:"task"` // checkin | activity | keepalive
	Account string    `json:"account"`
	OK      bool      `json:"ok"`
	Elapsed int64     `json:"elapsed_ms"`
	Detail  string    `json:"detail,omitempty"` // failure reason, e.g. "401"
	Delta   int64     `json:"delta,omitempty"`  // credit change, checkin only
}

// Store is a concurrency-safe file-backed history of samples, runs and usage.
//
// The zero Store is not usable; call Open.
type Store struct {
	mu  sync.Mutex
	dir string

	// samples is keyed by account, each slice sorted ascending by At.
	samples map[string][]Sample
	// runs is sorted ascending by At.
	runs []Run
	// usage is keyed by day, model and account. Its file write is debounced,
	// so the map is the authoritative state and dirty marks an unwritten change.
	usage      map[usageKey]UsageBucket
	usageDirty bool
	usageWrote time.Time

	// now is a test seam; production always uses time.Now.
	now func() time.Time
}

// Open loads the history stored in dir, creating dir when it does not exist.
// Missing data files are not an error; a corrupt one is, because dropping the
// history silently would hide the very failures the admin UI is meant to show.
// MigrateLegacy moves samples.json and runs.json from a previous store
// directory into dir. It only runs when dir has neither file yet, so a second
// start is a no-op and a half-migrated directory is never overwritten.
func MigrateLegacy(from, to string) error {
	if from == "" || to == "" || from == to {
		return nil
	}
	if _, err := os.Stat(filepath.Join(to, samplesFile)); err == nil {
		return nil
	}
	if _, err := os.Stat(filepath.Join(to, runsFile)); err == nil {
		return nil
	}
	moved := false
	for _, name := range []string{samplesFile, runsFile} {
		src := filepath.Join(from, name)
		if _, err := os.Stat(src); err != nil {
			continue
		}
		if err := os.MkdirAll(to, dirPerm); err != nil {
			return fmt.Errorf("store: migrate dir: %w", err)
		}
		if err := os.Rename(src, filepath.Join(to, name)); err != nil {
			return fmt.Errorf("store: migrate %s: %w", name, err)
		}
		moved = true
	}
	if moved {
		_ = os.Remove(from)
	}
	return nil
}

func Open(dir string) (*Store, error) {
	if dir == "" {
		return nil, errors.New("store: empty directory")
	}
	if err := os.MkdirAll(dir, dirPerm); err != nil {
		return nil, fmt.Errorf("store: create dir: %w", err)
	}
	samples, err := readSamples(filepath.Join(dir, samplesFile))
	if err != nil {
		return nil, err
	}
	runs, err := readRuns(filepath.Join(dir, runsFile))
	if err != nil {
		return nil, err
	}
	usage, err := readUsage(filepath.Join(dir, usageFile))
	if err != nil {
		return nil, err
	}
	s := &Store{dir: dir, now: time.Now}
	s.samples = normalizeSamples(samples)
	s.runs = normalizeRuns(runs)
	s.usage = usage
	return s, nil
}

// AppendSamples adds samples and rewrites samples.json once for the whole
// batch. Records older than the retention window and records beyond the
// per-account cap are dropped, oldest first. A no-op for an empty batch.
func (s *Store) AppendSamples(samples []Sample) error {
	if len(samples) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	// Build the next state on a copy and publish it only after the write
	// succeeded, so a failed write leaves memory consistent with the file.
	next := cloneSamples(s.samples)
	for _, sample := range samples {
		next[sample.Account] = append(next[sample.Account], sample)
	}
	cutoff := s.now().Add(-sampleRetention)
	for account, points := range next {
		points = trimSamples(points, cutoff)
		if len(points) == 0 {
			delete(next, account)
			continue
		}
		next[account] = points
	}

	raw, err := marshal(flattenSamples(next))
	if err != nil {
		return fmt.Errorf("store: encode samples: %w", err)
	}
	if err := writeFileAtomic(filepath.Join(s.dir, samplesFile), raw); err != nil {
		return fmt.Errorf("store: write samples: %w", err)
	}
	s.samples = next
	return nil
}

// Samples returns the samples for account at or after since, in ascending time
// order. An empty account matches every account. The result is a copy: callers
// may keep or modify it without affecting the Store.
func (s *Store) Samples(account string, since time.Time) ([]Sample, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if account != "" {
		points := s.samples[account]
		out := make([]Sample, 0, len(points))
		for _, sample := range points {
			if sample.At.Before(since) {
				continue
			}
			out = append(out, sample)
		}
		return out, nil
	}

	accounts := make([]string, 0, len(s.samples))
	total := 0
	for account, points := range s.samples {
		accounts = append(accounts, account)
		total += len(points)
	}
	slices.Sort(accounts)
	out := make([]Sample, 0, total)
	for _, account := range accounts {
		out = append(out, s.samples[account]...)
	}
	// Each account slice is already sorted; a stable sort keeps the per-account
	// order for equal timestamps.
	slices.SortStableFunc(out, func(a, b Sample) int { return a.At.Compare(b.At) })
	if since.IsZero() {
		return out, nil
	}
	kept := make([]Sample, 0, len(out))
	for _, sample := range out {
		if !sample.At.Before(since) {
			kept = append(kept, sample)
		}
	}
	return kept, nil
}

// AppendRuns adds run records and rewrites runs.json once for the whole batch.
// Only the newest maxRuns records are kept. A no-op for an empty batch.
func (s *Store) AppendRuns(runs []Run) error {
	if len(runs) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	next := make([]Run, 0, len(s.runs)+len(runs))
	next = append(next, s.runs...)
	next = append(next, runs...)
	next = trimRuns(next)

	raw, err := marshal(next)
	if err != nil {
		return fmt.Errorf("store: encode runs: %w", err)
	}
	if err := writeFileAtomic(filepath.Join(s.dir, runsFile), raw); err != nil {
		return fmt.Errorf("store: write runs: %w", err)
	}
	s.runs = next
	return nil
}

// Runs returns the retained run records, newest first. A limit of zero or less
// returns every retained record. The result is a copy: callers may modify it
// without affecting the Store.
func (s *Store) Runs(limit int) ([]Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if limit <= 0 || limit > len(s.runs) {
		limit = len(s.runs)
	}
	out := make([]Run, 0, limit)
	for i := len(s.runs) - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, s.runs[i])
	}
	return out, nil
}

// normalizeSamples sorts and caps samples read from disk. The retention window
// is not applied here because it is anchored to the append time, not to Open.
func normalizeSamples(samples []Sample) map[string][]Sample {
	m := make(map[string][]Sample, len(samples))
	for _, sample := range samples {
		m[sample.Account] = append(m[sample.Account], sample)
	}
	for account, points := range m {
		points = trimSamples(points, time.Time{})
		if len(points) == 0 {
			delete(m, account)
			continue
		}
		m[account] = points
	}
	return m
}

// flattenSamples returns every sample in a deterministic order: accounts are
// visited in lexical order so the same state always produces the same bytes,
// and each account's points stay in ascending time order.
func flattenSamples(m map[string][]Sample) []Sample {
	accounts := make([]string, 0, len(m))
	for account := range m {
		accounts = append(accounts, account)
	}
	slices.Sort(accounts)
	out := make([]Sample, 0, len(accounts))
	for _, account := range accounts {
		out = append(out, m[account]...)
	}
	return out
}

func cloneSamples(m map[string][]Sample) map[string][]Sample {
	out := make(map[string][]Sample, len(m))
	for account, points := range m {
		out[account] = append([]Sample(nil), points...)
	}
	return out
}

// trimSamples sorts points by time, drops everything strictly before cutoff
// (unless cutoff is zero) and keeps at most maxSamplesPerAccount points.
func trimSamples(points []Sample, cutoff time.Time) []Sample {
	slices.SortStableFunc(points, func(a, b Sample) int { return a.At.Compare(b.At) })
	if !cutoff.IsZero() {
		idx := slices.IndexFunc(points, func(sample Sample) bool { return !sample.At.Before(cutoff) })
		if idx < 0 {
			return points[:0]
		}
		points = points[idx:]
	}
	if len(points) > maxSamplesPerAccount {
		points = points[len(points)-maxSamplesPerAccount:]
	}
	return points
}

func normalizeRuns(runs []Run) []Run {
	return trimRuns(runs)
}

// trimRuns sorts runs by time and keeps the newest maxRuns records.
func trimRuns(runs []Run) []Run {
	slices.SortStableFunc(runs, func(a, b Run) int { return a.At.Compare(b.At) })
	if len(runs) > maxRuns {
		runs = runs[len(runs)-maxRuns:]
	}
	return runs
}

func readSamples(path string) ([]Sample, error) {
	var samples []Sample
	if err := readJSON(path, &samples); err != nil {
		return nil, fmt.Errorf("store: read samples: %w", err)
	}
	return samples, nil
}

func readRuns(path string) ([]Run, error) {
	var runs []Run
	if err := readJSON(path, &runs); err != nil {
		return nil, fmt.Errorf("store: read runs: %w", err)
	}
	return runs, nil
}

// readJSON decodes path into v. A missing or empty file leaves v at its zero
// value; anything unparseable is reported so the caller can surface it.
func readJSON(path string, v any) error {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return err
	}
	return nil
}

func marshal(v any) ([]byte, error) {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

// writeFileAtomic replaces path with data, following the same recipe as the
// pool state file: temp file in the same directory, write, fsync, rename. The
// temporary file is removed on every failure path.
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if err := f.Chmod(filePerm); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}
