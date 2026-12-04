package accountlogin

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// clock is a settable time source, so retention and timeout boundaries are
// tested without sleeping for minutes.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock {
	return &clock{t: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// saveRecorder counts Save calls and records the last path handed out.
type saveRecorder struct {
	mu    sync.Mutex
	calls int
	err   error
}

func (s *saveRecorder) Save(r Result) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.err != nil {
		return "", s.err
	}
	return "/auths/" + r.UID + ".json", nil
}

func (s *saveRecorder) Calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// quietLogf silences the registry; the log contract itself is checked by
// TestSignInLogsOneLinePerTransition.
func quietLogf(string, ...any) {}

// newRegistry builds a registry with a frozen clock and no poll loop, which is
// what the pure transition table needs.
func newRegistry(t *testing.T, o SignInsOptions) *SignIns {
	t.Helper()
	if o.Now == nil {
		o.Now = newClock().Now
	}
	if o.Logf == nil {
		o.Logf = quietLogf
	}
	r := NewSignIns(o)
	t.Cleanup(r.Close)
	return r
}

// TestSignInTransitionTable is the state machine's contract, one row per
// transition the status endpoint can render.
func TestSignInTransitionTable(t *testing.T) {
	type want struct {
		status Status
		uid    string
		file   string
		reason string
	}
	tests := []struct {
		name  string
		drive func(r *SignIns, c *clock, save *saveRecorder) Snapshot
		want  want
	}{
		{
			name: "pending until the browser answers",
			drive: func(r *SignIns, _ *clock, _ *saveRecorder) Snapshot {
				r.Begin("st-1", "cn", "https://example.test/a")
				return r.Snapshot("st-1")
			},
			want: want{status: StatusPending},
		},
		{
			name: "pending to added writes the credential once",
			drive: func(r *SignIns, _ *clock, save *saveRecorder) Snapshot {
				r.Begin("st-1", "cn", "https://example.test/a")
				return r.Finish("st-1", Result{UID: "uid-1"}, nil)
			},
			want: want{status: StatusAdded, uid: "uid-1", file: "/auths/uid-1.json"},
		},
		{
			name: "pending to failed keeps the reason",
			drive: func(r *SignIns, _ *clock, _ *saveRecorder) Snapshot {
				r.Begin("st-1", "cn", "https://example.test/a")
				return r.Finish("st-1", Result{}, errors.New("upstream status 500: boom"))
			},
			want: want{status: StatusFailed, reason: "upstream status 500: boom"},
		},
		{
			name: "pending to expired on timeout",
			drive: func(r *SignIns, _ *clock, _ *saveRecorder) Snapshot {
				r.Begin("st-1", "cn", "https://example.test/a")
				return r.Finish("st-1", Result{}, ErrExpired)
			},
			want: want{status: StatusExpired, reason: "timeout"},
		},
		{
			name: "unknown state is expired, never failed",
			drive: func(r *SignIns, _ *clock, _ *saveRecorder) Snapshot {
				return r.Snapshot("never-started")
			},
			want: want{status: StatusExpired, reason: "unknown state"},
		},
		{
			name: "save failure is a failure with a reason",
			drive: func(r *SignIns, _ *clock, save *saveRecorder) Snapshot {
				save.err = errors.New("permission denied")
				r.Begin("st-1", "cn", "https://example.test/a")
				return r.Finish("st-1", Result{UID: "uid-1"}, nil)
			},
			want: want{status: StatusFailed, reason: "save credential: permission denied"},
		},
		{
			name: "pending past its deadline is expired even without a loop tick",
			drive: func(r *SignIns, c *clock, _ *saveRecorder) Snapshot {
				r.Begin("st-1", "cn", "https://example.test/a")
				c.Advance(DefaultTimeout + time.Second)
				return r.Snapshot("st-1")
			},
			want: want{status: StatusExpired, reason: "timeout"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := newClock()
			save := &saveRecorder{}
			r := newRegistry(t, SignInsOptions{Save: save.Save, Now: c.Now})
			got := tc.drive(r, c, save)
			if got.Status != tc.want.status {
				t.Fatalf("status = %q, want %q", got.Status, tc.want.status)
			}
			if got.UID != tc.want.uid {
				t.Fatalf("uid = %q, want %q", got.UID, tc.want.uid)
			}
			if got.File != tc.want.file {
				t.Fatalf("file = %q, want %q", got.File, tc.want.file)
			}
			if got.Reason != tc.want.reason {
				t.Fatalf("reason = %q, want %q", got.Reason, tc.want.reason)
			}
		})
	}
}

// TestSignInTerminalAnswerIsFrozen covers the reported defect's core promise:
// once a sign-in is terminal, every later read inside the retention window
// returns the same answer, and nothing is written again.
func TestSignInTerminalAnswerIsFrozen(t *testing.T) {
	c := newClock()
	save := &saveRecorder{}
	r := newRegistry(t, SignInsOptions{Save: save.Save, Now: c.Now})

	r.Begin("st-1", "cn", "https://example.test/a")
	first := r.Finish("st-1", Result{UID: "uid-1"}, nil)
	if first.Status != StatusAdded {
		t.Fatalf("status = %q, want added", first.Status)
	}

	// Re-firing the poll loop (a race between the tick and the timeout) must not
	// change the answer or write a second file.
	after := r.Finish("st-1", Result{}, ErrExpired)
	if after.Status != StatusAdded || after.UID != "uid-1" {
		t.Fatalf("second terminal write changed the answer: %+v", after)
	}

	for i := 1; i <= 5; i++ {
		c.Advance(time.Minute)
		got := r.Snapshot("st-1")
		if got != first {
			t.Fatalf("read %d after %s differs:\n got %+v\nwant %+v", i, time.Duration(i)*time.Minute, got, first)
		}
	}
	if n := save.Calls(); n != 1 {
		t.Fatalf("Save called %d times, want exactly 1", n)
	}
}

// TestSignInRetentionWindow pins the promised ten minutes: the answer survives,
// and one second after that the state reads as expired.
func TestSignInRetentionWindow(t *testing.T) {
	c := newClock()
	r := newRegistry(t, SignInsOptions{Save: (&saveRecorder{}).Save, Now: c.Now})
	r.Begin("st-1", "cn", "https://example.test/a")
	r.Finish("st-1", Result{UID: "uid-1"}, nil)

	if DefaultKeep < 10*time.Minute {
		t.Fatalf("DefaultKeep = %s, must be at least ten minutes", DefaultKeep)
	}
	c.Advance(10 * time.Minute)
	if got := r.Snapshot("st-1"); got.Status != StatusAdded || got.UID != "uid-1" {
		t.Fatalf("terminal answer dropped inside the retention window: %+v", got)
	}
	c.Advance(time.Second)
	got := r.Snapshot("st-1")
	if got.Status != StatusExpired {
		t.Fatalf("status after the retention window = %q, want expired", got.Status)
	}
	if got.UID != "" {
		t.Fatalf("expired answer still names an account: %+v", got)
	}
}

// TestSignInConcurrentQueriesSaveOnce is the two-tabs case: ten readers of a
// finished state must not produce a second credential write, and must all see
// the same answer.
func TestSignInConcurrentQueriesSaveOnce(t *testing.T) {
	c := newClock()
	save := &saveRecorder{}
	r := newRegistry(t, SignInsOptions{Save: save.Save, Now: c.Now})
	r.Begin("st-1", "cn", "https://example.test/a")
	want := r.Finish("st-1", Result{UID: "uid-1"}, nil)

	var wg sync.WaitGroup
	results := make([]Snapshot, 10)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = r.Snapshot("st-1")
		}(i)
	}
	wg.Wait()
	for i, got := range results {
		if got != want {
			t.Fatalf("reader %d saw %+v, want %+v", i, got, want)
		}
	}
	if n := save.Calls(); n != 1 {
		t.Fatalf("Save called %d times under concurrent reads, want 1", n)
	}
}

// TestSignInConcurrentFinishSavesOnce races the two writers a retried poll loop
// could produce: exactly one of them writes the file.
func TestSignInConcurrentFinishSavesOnce(t *testing.T) {
	save := &saveRecorder{}
	r := newRegistry(t, SignInsOptions{Save: save.Save})
	r.Begin("st-1", "cn", "https://example.test/a")

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r.Finish("st-1", Result{UID: fmt.Sprintf("uid-%d", i)}, nil)
		}(i)
	}
	wg.Wait()
	if n := save.Calls(); n != 1 {
		t.Fatalf("Save called %d times, want exactly 1", n)
	}
	got := r.Snapshot("st-1")
	if got.Status != StatusAdded {
		t.Fatalf("status = %q, want added", got.Status)
	}
}

// TestSignInBeginStartsOneLoop covers the duplicate-POST defect: ten Begin
// calls for one state must leave one poll loop, so the upstream sees one
// conversation and the credential is saved once.
func TestSignInBeginStartsOneLoop(t *testing.T) {
	var (
		polling  atomic.Int32 // loops inside Poll right now
		maxSeen  atomic.Int32
		polls    atomic.Int32
		mu       sync.Mutex
		finished bool
	)
	poll := func(ctx context.Context, realm, state string) (Result, error) {
		cur := polling.Add(1)
		defer polling.Add(-1)
		for {
			old := maxSeen.Load()
			if cur <= old || maxSeen.CompareAndSwap(old, cur) {
				break
			}
		}
		polls.Add(1)
		mu.Lock()
		done := finished
		mu.Unlock()
		if done {
			return Result{UID: "uid-1"}, nil
		}
		return Result{}, ErrPending
	}
	save := &saveRecorder{}
	r := NewSignIns(SignInsOptions{Poll: poll, Save: save.Save, Interval: time.Millisecond})
	t.Cleanup(r.Close)

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.Begin("st-1", "cn", "https://example.test/a")
		}()
	}
	wg.Wait()

	// Let the loop tick, then approve the sign-in.
	time.Sleep(20 * time.Millisecond)
	mu.Lock()
	finished = true
	mu.Unlock()

	waitStatus(t, 2*time.Second, r, "st-1", StatusAdded)
	if n := save.Calls(); n != 1 {
		t.Fatalf("Save called %d times, want 1", n)
	}
	if n := maxSeen.Load(); n > 1 {
		t.Fatalf("%d poll loops ran concurrently for one state, want 1", n)
	}
}

// TestSignInTimeoutEndsTheLoop drives the timeout branch end to end: pending
// forever becomes expired, and polling stops.
func TestSignInTimeoutEndsTheLoop(t *testing.T) {
	var polls atomic.Int32
	r := NewSignIns(SignInsOptions{
		Poll: func(context.Context, string, string) (Result, error) {
			polls.Add(1)
			return Result{}, ErrPending
		},
		Save:     (&saveRecorder{}).Save,
		Interval: time.Millisecond,
		Timeout:  25 * time.Millisecond,
		Logf:     quietLogf,
	})
	t.Cleanup(r.Close)
	r.Begin("st-1", "cn", "https://example.test/a")

	got := waitStatus(t, 2*time.Second, r, "st-1", StatusExpired)
	if got.Reason != "timeout" {
		t.Fatalf("reason = %q, want timeout", got.Reason)
	}
	settled := polls.Load()
	time.Sleep(30 * time.Millisecond)
	if n := polls.Load(); n != settled {
		t.Fatalf("poll loop kept running after the timeout: %d then %d polls", settled, n)
	}
}

// TestSignInHardFailureFailsAfterThreeAttempts keeps the retry policy honest: a
// single blip is retried, three in a row fail the sign-in with upstream's text.
func TestSignInHardFailureFailsAfterThreeAttempts(t *testing.T) {
	var calls atomic.Int32
	r := NewSignIns(SignInsOptions{
		Poll: func(context.Context, string, string) (Result, error) {
			n := calls.Add(1)
			if n == 1 {
				return Result{}, ErrPending // one blip-free pending tick
			}
			return Result{}, errors.New("upstream status 502: bad gateway")
		},
		Save:     (&saveRecorder{}).Save,
		Interval: time.Millisecond,
		Logf:     quietLogf,
	})
	t.Cleanup(r.Close)
	r.Begin("st-1", "cn", "https://example.test/a")
	got := waitStatus(t, 2*time.Second, r, "st-1", StatusFailed)
	if got.Reason != "upstream status 502: bad gateway" {
		t.Fatalf("reason = %q", got.Reason)
	}
	// pending tick, then three failures: the fourth call is the one that ends it.
	if n := calls.Load(); n != 4 {
		t.Fatalf("poll calls = %d, want 4", n)
	}
}

// TestSignInUnknownStateNeverDrivesUpstream: a status read is a lookup, not an
// action. A stale tab must not be able to make the server poll or save.
func TestSignInUnknownStateNeverDrivesUpstream(t *testing.T) {
	var polls atomic.Int32
	save := &saveRecorder{}
	r := newRegistry(t, SignInsOptions{
		Poll: func(context.Context, string, string) (Result, error) {
			polls.Add(1)
			return Result{UID: "uid"}, nil
		},
		Save: save.Save,
	})
	for i := 0; i < 10; i++ {
		if got := r.Snapshot("ghost"); got.Status != StatusExpired {
			t.Fatalf("unknown state answered %q, want expired", got.Status)
		}
	}
	if polls.Load() != 0 || save.Calls() != 0 {
		t.Fatalf("a status read triggered work: polls=%d saves=%d", polls.Load(), save.Calls())
	}
}

// TestSignInLogsOneLinePerTransition pins the diagnostic contract: start, saved
// and failed/expired each log exactly one line with stable fields.
func TestSignInLogsOneLinePerTransition(t *testing.T) {
	var (
		mu    sync.Mutex
		lines []string
	)
	logf := func(format string, args ...any) {
		mu.Lock()
		lines = append(lines, fmt.Sprintf(format, args...))
		mu.Unlock()
	}
	// One tick per hour: the loop logs its start line and then stays out of the
	// way, so the assertion sees exactly the two lines this test is about.
	pending := func(context.Context, string, string) (Result, error) {
		return Result{}, ErrPending
	}
	r := newRegistry(t, SignInsOptions{
		Poll:     pending,
		Save:     (&saveRecorder{}).Save,
		Interval: time.Hour,
		Logf:     logf,
	})
	r.Begin("st-login-1", "cn", "https://example.test/a")
	r.Finish("st-login-1", Result{UID: "uid-9"}, nil)
	r.Snapshot("st-login-1")

	mu.Lock()
	defer mu.Unlock()
	if len(lines) != 2 {
		t.Fatalf("got %d log lines, want 2 (start, saved):\n%s", len(lines), lines)
	}
	if !strings.Contains(lines[0], "INFO: [login] watch state=st-login") ||
		!strings.Contains(lines[0], "realm=cn") {
		t.Fatalf("start line wrong: %s", lines[0])
	}
	for _, want := range []string{"INFO: [login] saved state=st-login", "uid=uid-9", "file=/auths/uid-9.json"} {
		if !strings.Contains(lines[1], want) {
			t.Fatalf("saved line missing %q: %s", want, lines[1])
		}
	}
}

// TestSignInLogsFailedAndExpired keeps the two failure lines distinguishable.
func TestSignInLogsFailedAndExpired(t *testing.T) {
	var (
		mu    sync.Mutex
		lines []string
	)
	logf := func(format string, args ...any) {
		mu.Lock()
		lines = append(lines, fmt.Sprintf(format, args...))
		mu.Unlock()
	}
	r := newRegistry(t, SignInsOptions{Save: (&saveRecorder{}).Save, Logf: logf})
	r.Begin("st-fail-1", "cn", "https://example.test/a")
	r.Finish("st-fail-1", Result{}, errors.New("boom"))
	r.Snapshot("ghost-state")

	mu.Lock()
	defer mu.Unlock()
	if len(lines) != 2 {
		t.Fatalf("got %d lines, want 2:\n%s", len(lines), lines)
	}
	if !strings.Contains(lines[0], "WARN: [login] failed state=st-fail") || !strings.Contains(lines[0], `reason="boom"`) {
		t.Fatalf("failed line wrong: %s", lines[0])
	}
	if !strings.Contains(lines[1], "INFO: [login] expired state=ghost-st") || !strings.Contains(lines[1], "reason=unknown") {
		t.Fatalf("expired line wrong: %s", lines[1])
	}
}

// waitStatus polls the registry until the state reaches want.
func waitStatus(t *testing.T, d time.Duration, r *SignIns, state string, want Status) Snapshot {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if got := r.Snapshot(state); got.Status == want {
			return got
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("state %q never reached %q (last %q)", state, want, r.Snapshot(state).Status)
	return Snapshot{}
}
