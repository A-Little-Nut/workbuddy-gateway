package store

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func openStore(t *testing.T) (*Store, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "data")
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	return s, dir
}

func TestOpenCreatesDirectoryAndReadsEmptyHistory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat dir: %v", err)
	}
	if !info.IsDir() {
		t.Fatalf("%s is not a directory", dir)
	}
	if runtime.GOOS != "windows" {
		if perm := info.Mode().Perm(); perm != 0o700 {
			t.Fatalf("dir perm = %04o, want 0700", perm)
		}
	}

	samples, err := s.Samples("", time.Time{})
	if err != nil {
		t.Fatalf("samples: %v", err)
	}
	if samples == nil || len(samples) != 0 {
		t.Fatalf("samples = %#v, want empty non-nil slice", samples)
	}
	runs, err := s.Runs(10)
	if err != nil {
		t.Fatalf("runs: %v", err)
	}
	if runs == nil || len(runs) != 0 {
		t.Fatalf("runs = %#v, want empty non-nil slice", runs)
	}
}

func TestAppendSamplesAndReadBack(t *testing.T) {
	s, dir := openStore(t)
	base := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	batch := []Sample{
		{At: base.Add(2 * time.Minute), Account: "b", Credits: 20},
		{At: base, Account: "a", Credits: 10},
		{At: base.Add(time.Minute), Account: "a", Credits: 15},
	}
	if err := s.AppendSamples(batch); err != nil {
		t.Fatalf("append: %v", err)
	}

	got, err := s.Samples("a", time.Time{})
	if err != nil {
		t.Fatalf("samples: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("account a: got %d samples, want 2", len(got))
	}
	if got[0].Credits != 10 || got[1].Credits != 15 {
		t.Fatalf("account a order/values = %+v", got)
	}
	if !got[0].At.Equal(base) || !got[1].At.Equal(base.Add(time.Minute)) {
		t.Fatalf("account a times = %v, %v", got[0].At, got[1].At)
	}

	all, err := s.Samples("", time.Time{})
	if err != nil {
		t.Fatalf("all samples: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("all: got %d samples, want 3", len(all))
	}
	for i := 1; i < len(all); i++ {
		if all[i].At.Before(all[i-1].At) {
			t.Fatalf("all samples not ascending: %+v", all)
		}
	}

	// The history must survive a reopen.
	reopened, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	again, err := reopened.Samples("", time.Time{})
	if err != nil {
		t.Fatalf("reopened samples: %v", err)
	}
	if len(again) != 3 {
		t.Fatalf("reopened: got %d samples, want 3", len(again))
	}
}

func TestSamplesFiltersByAccountAndSince(t *testing.T) {
	s, _ := openStore(t)
	base := time.Now().Add(-2 * time.Hour).UTC().Truncate(time.Second)
	batch := []Sample{
		{At: base, Account: "a", Credits: 1},
		{At: base.Add(10 * time.Minute), Account: "a", Credits: 2},
		{At: base.Add(20 * time.Minute), Account: "a", Credits: 3},
		{At: base.Add(30 * time.Minute), Account: "b", Credits: 4},
	}
	if err := s.AppendSamples(batch); err != nil {
		t.Fatalf("append: %v", err)
	}

	got, err := s.Samples("a", base.Add(10*time.Minute))
	if err != nil {
		t.Fatalf("samples: %v", err)
	}
	if len(got) != 2 || got[0].Credits != 2 || got[1].Credits != 3 {
		t.Fatalf("filtered a = %+v, want credits 2 then 3 (since is inclusive)", got)
	}

	all, err := s.Samples("", base.Add(25*time.Minute))
	if err != nil {
		t.Fatalf("all samples: %v", err)
	}
	if len(all) != 1 || all[0].Account != "b" {
		t.Fatalf("filtered all = %+v, want only account b", all)
	}

	none, err := s.Samples("missing", time.Time{})
	if err != nil {
		t.Fatalf("missing account: %v", err)
	}
	if len(none) != 0 {
		t.Fatalf("missing account returned %+v", none)
	}
}

func TestRunsNewestFirstRespectsLimit(t *testing.T) {
	s, _ := openStore(t)
	base := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	batch := make([]Run, 0, 10)
	for i := range 10 {
		batch = append(batch, Run{
			At:      base.Add(time.Duration(i) * time.Minute),
			Task:    "checkin",
			Account: "a",
			OK:      i%2 == 0,
			Elapsed: int64(i * 100),
			Delta:   int64(i),
		})
	}
	if err := s.AppendRuns(batch); err != nil {
		t.Fatalf("append runs: %v", err)
	}

	got, err := s.Runs(3)
	if err != nil {
		t.Fatalf("runs: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("got %d runs, want 3", len(got))
	}
	for i := 1; i < len(got); i++ {
		if got[i].At.After(got[i-1].At) {
			t.Fatalf("runs not newest first: %+v", got)
		}
	}
	if got[0].Delta != 9 || got[1].Delta != 8 || got[2].Delta != 7 {
		t.Fatalf("limit picked the wrong runs: %+v", got)
	}

	all, err := s.Runs(0)
	if err != nil {
		t.Fatalf("runs all: %v", err)
	}
	if len(all) != 10 {
		t.Fatalf("limit 0 returned %d runs, want all 10", len(all))
	}

	over, err := s.Runs(1000)
	if err != nil {
		t.Fatalf("runs over: %v", err)
	}
	if len(over) != 10 {
		t.Fatalf("limit above size returned %d runs, want 10", len(over))
	}
}

func TestSamplesTrimmedToPerAccountCap(t *testing.T) {
	s, _ := openStore(t)
	const total = maxSamplesPerAccount + 84
	base := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	batch := make([]Sample, 0, total)
	for i := range total {
		batch = append(batch, Sample{
			At:      base.Add(time.Duration(i) * time.Second),
			Account: "a",
			Credits: int64(i),
		})
	}
	if err := s.AppendSamples(batch); err != nil {
		t.Fatalf("append: %v", err)
	}

	got, err := s.Samples("a", time.Time{})
	if err != nil {
		t.Fatalf("samples: %v", err)
	}
	if len(got) != maxSamplesPerAccount {
		t.Fatalf("got %d samples, want cap %d", len(got), maxSamplesPerAccount)
	}
	if want := int64(total - maxSamplesPerAccount); got[0].Credits != want {
		t.Fatalf("oldest kept credits = %d, want %d", got[0].Credits, want)
	}
	if got[len(got)-1].Credits != int64(total-1) {
		t.Fatalf("newest kept credits = %d, want %d", got[len(got)-1].Credits, total-1)
	}

	// The cap must also hold when the points arrive in separate batches.
	if err := s.AppendSamples([]Sample{{
		At:      base.Add(time.Duration(total) * time.Second),
		Account: "a",
		Credits: int64(total),
	}}); err != nil {
		t.Fatalf("append extra: %v", err)
	}
	got, err = s.Samples("a", time.Time{})
	if err != nil {
		t.Fatalf("samples after extra: %v", err)
	}
	if len(got) != maxSamplesPerAccount {
		t.Fatalf("after extra batch got %d samples, want %d", len(got), maxSamplesPerAccount)
	}
	if got[len(got)-1].Credits != int64(total) {
		t.Fatalf("newest after extra batch = %d", got[len(got)-1].Credits)
	}
	if got[0].Credits != int64(total-maxSamplesPerAccount+1) {
		t.Fatalf("oldest after extra batch = %d", got[0].Credits)
	}

	// Other accounts have their own budget.
	if err := s.AppendSamples([]Sample{{
		At:      base,
		Account: "b",
		Credits: 1,
	}}); err != nil {
		t.Fatalf("append b: %v", err)
	}
	other, err := s.Samples("b", time.Time{})
	if err != nil {
		t.Fatalf("samples b: %v", err)
	}
	if len(other) != 1 {
		t.Fatalf("account b got %d samples, want 1", len(other))
	}
}

func TestSamplesTrimmedToRetentionWindow(t *testing.T) {
	s, _ := openStore(t)
	fixed := time.Now().UTC().Truncate(time.Second)
	s.now = func() time.Time { return fixed }

	if err := s.AppendSamples([]Sample{
		{At: fixed.Add(-sampleRetention - time.Minute), Account: "a", Credits: 1},
		{At: fixed.Add(-sampleRetention), Account: "a", Credits: 2},
		{At: fixed.Add(-time.Hour), Account: "a", Credits: 3},
	}); err != nil {
		t.Fatalf("append: %v", err)
	}

	got, err := s.Samples("a", time.Time{})
	if err != nil {
		t.Fatalf("samples: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d samples, want 2 inside the window", len(got))
	}
	if got[0].Credits != 2 || got[1].Credits != 3 {
		t.Fatalf("window kept %+v, want credits 2 and 3", got)
	}
}

func TestRunsTrimmedToCap(t *testing.T) {
	s, _ := openStore(t)
	total := maxRuns + 100
	base := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	batch := make([]Run, 0, total)
	for i := range total {
		batch = append(batch, Run{
			At:      base.Add(time.Duration(i) * time.Second),
			Task:    "activity",
			Account: "a",
			OK:      true,
			Elapsed: int64(i),
		})
	}
	if err := s.AppendRuns(batch); err != nil {
		t.Fatalf("append runs: %v", err)
	}

	got, err := s.Runs(0)
	if err != nil {
		t.Fatalf("runs: %v", err)
	}
	if len(got) != maxRuns {
		t.Fatalf("got %d runs, want cap %d", len(got), maxRuns)
	}
	if got[0].Elapsed != int64(total-1) {
		t.Fatalf("newest elapsed = %d, want %d", got[0].Elapsed, total-1)
	}
	if last := got[len(got)-1]; last.Elapsed != int64(total-maxRuns) {
		t.Fatalf("oldest elapsed = %d, want %d", last.Elapsed, total-maxRuns)
	}
}

func TestConcurrentAppendsLoseNothing(t *testing.T) {
	s, dir := openStore(t)
	const (
		workers       = 100
		perWorker     = 3
		runsPerWorker = 2
	)
	base := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)

	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			account := fmt.Sprintf("acc-%03d", w)
			samples := make([]Sample, 0, perWorker)
			for i := range perWorker {
				samples = append(samples, Sample{
					At:      base.Add(time.Duration(w*perWorker+i) * time.Second),
					Account: account,
					Credits: int64(w*perWorker + i),
				})
			}
			if err := s.AppendSamples(samples); err != nil {
				errs <- fmt.Errorf("worker %d samples: %w", w, err)
				return
			}
			runs := make([]Run, 0, runsPerWorker)
			for i := range runsPerWorker {
				runs = append(runs, Run{
					At:      base.Add(time.Duration(w*runsPerWorker+i) * time.Second),
					Task:    "keepalive",
					Account: account,
					OK:      true,
					Elapsed: int64(i),
				})
			}
			if err := s.AppendRuns(runs); err != nil {
				errs <- fmt.Errorf("worker %d runs: %w", w, err)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent append: %v", err)
	}

	all, err := s.Samples("", time.Time{})
	if err != nil {
		t.Fatalf("samples: %v", err)
	}
	if len(all) != workers*perWorker {
		t.Fatalf("got %d samples, want %d", len(all), workers*perWorker)
	}
	seen := make(map[int64]bool, len(all))
	for _, sample := range all {
		seen[sample.Credits] = true
	}
	if len(seen) != workers*perWorker {
		t.Fatalf("got %d distinct credits, want %d", len(seen), workers*perWorker)
	}

	runs, err := s.Runs(0)
	if err != nil {
		t.Fatalf("runs: %v", err)
	}
	if len(runs) != workers*runsPerWorker {
		t.Fatalf("got %d runs, want %d", len(runs), workers*runsPerWorker)
	}

	// Everything that survived in memory must also be on disk, and the file
	// must still be valid JSON.
	reopened, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen after concurrent appends: %v", err)
	}
	persisted, err := reopened.Samples("", time.Time{})
	if err != nil {
		t.Fatalf("reopened samples: %v", err)
	}
	if len(persisted) != len(all) {
		t.Fatalf("persisted %d samples, memory holds %d", len(persisted), len(all))
	}
}

func TestCorruptJSONReturnsContextualError(t *testing.T) {
	t.Run("samples", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, samplesFile), []byte("{not json"), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
		if _, err := Open(dir); err == nil {
			t.Fatal("Open on corrupt samples.json returned no error")
		} else if !strings.Contains(err.Error(), "store: read samples:") {
			t.Fatalf("error = %q, want it to mention reading samples", err)
		}
	})

	t.Run("runs", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, runsFile), []byte("["), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
		if _, err := Open(dir); err == nil {
			t.Fatal("Open on corrupt runs.json returned no error")
		} else if !strings.Contains(err.Error(), "store: read runs:") {
			t.Fatalf("error = %q, want it to mention reading runs", err)
		}
	})
}

func TestFileContentsAndPermissions(t *testing.T) {
	s, dir := openStore(t)
	base := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	if err := s.AppendSamples([]Sample{{At: base, Account: "a", Credits: 7}}); err != nil {
		t.Fatalf("append samples: %v", err)
	}
	if err := s.AppendRuns([]Run{{At: base, Task: "checkin", Account: "a", OK: true, Delta: 7}}); err != nil {
		t.Fatalf("append runs: %v", err)
	}

	for _, name := range []string{samplesFile, runsFile} {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("stat %s: %v", name, err)
		}
		if runtime.GOOS != "windows" {
			if perm := info.Mode().Perm(); perm != 0o600 {
				t.Fatalf("%s perm = %04o, want 0600", name, perm)
			}
		}
	}

	rawSamples, err := os.ReadFile(filepath.Join(dir, samplesFile))
	if err != nil {
		t.Fatalf("read samples file: %v", err)
	}
	var samples []Sample
	if err := json.Unmarshal(rawSamples, &samples); err != nil {
		t.Fatalf("samples file is not a JSON array of samples: %v", err)
	}
	if len(samples) != 1 || samples[0].Credits != 7 {
		t.Fatalf("samples file = %+v", samples)
	}

	rawRuns, err := os.ReadFile(filepath.Join(dir, runsFile))
	if err != nil {
		t.Fatalf("read runs file: %v", err)
	}
	var runs []Run
	if err := json.Unmarshal(rawRuns, &runs); err != nil {
		t.Fatalf("runs file is not a JSON array of runs: %v", err)
	}
	if len(runs) != 1 || runs[0].Task != "checkin" || !runs[0].OK {
		t.Fatalf("runs file = %+v", runs)
	}
}

func TestNoTempFilesLeftBehind(t *testing.T) {
	s, dir := openStore(t)
	base := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	for i := range 5 {
		if err := s.AppendSamples([]Sample{{
			At:      base.Add(time.Duration(i) * time.Second),
			Account: "a",
			Credits: int64(i),
		}}); err != nil {
			t.Fatalf("append samples %d: %v", i, err)
		}
		if err := s.AppendRuns([]Run{{
			At:      base.Add(time.Duration(i) * time.Second),
			Task:    "checkin",
			Account: "a",
			OK:      true,
		}}); err != nil {
			t.Fatalf("append runs %d: %v", i, err)
		}
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	if len(names) != 2 || names[0] != runsFile || names[1] != samplesFile {
		t.Fatalf("dir contains %v, want exactly [%s %s]", names, runsFile, samplesFile)
	}
}

func TestReadsReturnCopies(t *testing.T) {
	s, _ := openStore(t)
	base := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	if err := s.AppendSamples([]Sample{
		{At: base, Account: "a", Credits: 1},
		{At: base.Add(time.Minute), Account: "a", Credits: 2},
	}); err != nil {
		t.Fatalf("append samples: %v", err)
	}
	if err := s.AppendRuns([]Run{
		{At: base, Task: "checkin", Account: "a", OK: true, Detail: "401"},
	}); err != nil {
		t.Fatalf("append runs: %v", err)
	}

	samples, err := s.Samples("a", time.Time{})
	if err != nil {
		t.Fatalf("samples: %v", err)
	}
	samples[0].Credits = 999
	samples[0].Account = "mutated"
	samples = append(samples, Sample{Account: "extra"})

	again, err := s.Samples("a", time.Time{})
	if err != nil {
		t.Fatalf("samples again: %v", err)
	}
	if len(again) != 2 || again[0].Credits != 1 || again[0].Account != "a" {
		t.Fatalf("store state changed through returned slice: %+v", again)
	}

	runs, err := s.Runs(1)
	if err != nil {
		t.Fatalf("runs: %v", err)
	}
	runs[0].Detail = "mutated"
	runsAgain, err := s.Runs(1)
	if err != nil {
		t.Fatalf("runs again: %v", err)
	}
	if runsAgain[0].Detail != "401" {
		t.Fatalf("run detail mutated: %+v", runsAgain)
	}
}

func TestEmptyAppendIsNoop(t *testing.T) {
	s, dir := openStore(t)
	if err := s.AppendSamples(nil); err != nil {
		t.Fatalf("append empty samples: %v", err)
	}
	if err := s.AppendRuns([]Run{}); err != nil {
		t.Fatalf("append empty runs: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("empty append wrote files: %v", entries)
	}
}

func TestOpenRejectsEmptyDir(t *testing.T) {
	if _, err := Open(""); err == nil {
		t.Fatal("Open(\"\") returned no error")
	}
}

func TestMigrateLegacyMovesOnce(t *testing.T) {
	legacy, current := t.TempDir()+"/data", t.TempDir()
	if err := os.MkdirAll(legacy, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{samplesFile, runsFile} {
		if err := os.WriteFile(filepath.Join(legacy, name), []byte("[]"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := MigrateLegacy(legacy, current); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	for _, name := range []string{samplesFile, runsFile} {
		if _, err := os.Stat(filepath.Join(current, name)); err != nil {
			t.Fatalf("%s not moved: %v", name, err)
		}
	}
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Fatalf("legacy dir still there: %v", err)
	}
	// A store that already holds data must not be overwritten by a second run.
	if err := os.WriteFile(filepath.Join(current, runsFile), []byte("[{\"task\":\"x\"}]"), 0o600); err != nil {
		t.Fatal(err)
	}
	fresh := t.TempDir() + "/data"
	_ = os.MkdirAll(fresh, 0o700)
	_ = os.WriteFile(filepath.Join(fresh, runsFile), []byte("[]"), 0o600)
	if err := MigrateLegacy(fresh, current); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(current, runsFile))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "[{\"task\":\"x\"}]" {
		t.Fatalf("existing store was overwritten: %s", data)
	}
}
