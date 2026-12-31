package raglit

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The property the Runner exists for, through the real runner pool: a
// document stuck on ONE model must not hold up documents that need a different
// one.
//
// The daemon has had three answers to this. First a single serial loop, where a
// forty-minute scan held every index's queue. Then two lanes with slot counts,
// which fixed the symptom by classifying work as heavy or light. Now per-model
// admission, which fixes the cause: what serialised a transcription against an
// embedding was never that they were the same KIND of work, it was one shared
// "the GPU admits one" budget covering models that live on different cards.
//
// The slow document here never finishes — it blocks inside the fetch until the
// test releases it. If the rest can only proceed once it is done, this test
// times out, which is precisely the old behaviour.
func TestRunner_OneStuckDocumentDoesNotStallTheRest(t *testing.T) {
	root := t.TempDir()
	reg, err := OpenScopedRegistry(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reg.Close() })
	st, err := reg.Get("main")
	if err != nil {
		t.Fatal(err)
	}

	// Queued FIRST, so any scheduler handing work out in order reaches it before
	// the rest.
	if _, err := st.Enqueue("file:///corpus/twenty-two-page-scan.pdf", ""); err != nil {
		t.Fatal(err)
	}
	const others = 3
	for i := 0; i < others; i++ {
		if _, err := st.Enqueue(fmt.Sprintf("file:///corpus/notes-%d.md", i), ""); err != nil {
			t.Fatal(err)
		}
	}

	release := make(chan struct{})
	var stuckStarted atomic.Int32
	newWorker := func(s *Store) *Worker {
		return &Worker{
			Store: s,
			Fetcher: func(ctx context.Context, url string) (Fetched, error) {
				// Stands in for a long vision call: the scan blocks, everything
				// else returns immediately.
				if LaneFor(url) == LaneHeavy {
					stuckStarted.Add(1)
					select {
					case <-release:
					case <-ctx.Done():
					}
					return Fetched{}, context.Canceled
				}
				return Fetched{Data: []byte("a light document, indexed in milliseconds")}, nil
			},
		}
	}

	r := startRunner(t, reg, 4, newWorker)

	// Establish the premise before testing the conclusion: the slow document must
	// really be in flight, or "the others finished" says nothing.
	for start := time.Now(); stuckStarted.Load() == 0; {
		if time.Since(start) > 10*time.Second {
			t.Fatal("the slow document never started — the test cannot prove anything")
		}
		time.Sleep(10 * time.Millisecond)
	}

	deadline := time.Now().Add(20 * time.Second)
	for {
		done, err := st.Jobs("done", 20)
		if err != nil {
			t.Fatal(err)
		}
		if len(done) >= others {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d of %d fast documents finished while one was stuck — "+
				"work is queued behind a document it has nothing to do with", len(done), others)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if stuckStarted.Load() != 1 {
		t.Fatalf("the slow document ran %d times", stuckStarted.Load())
	}
	close(release)
	r.CutOff()
}

// The queue must never mark more jobs `running` than it has runners.
//
// The claim is what writes `running` to the row, so a claimer that runs ahead of
// its runners reports work that nothing is doing — the same lie owner_pid exists
// to expose, told by the scheduler itself. Observed on the live daemon: a
// one-slot lane ran one job and reported two.
func TestRunner_NeverClaimsMoreThanItCanRun(t *testing.T) {
	root := t.TempDir()
	reg, err := OpenScopedRegistry(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reg.Close() })
	st, err := reg.Get("main")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 8; i++ {
		if _, err := st.Enqueue(fmt.Sprintf("file:///scan-%d.pdf", i), ""); err != nil {
			t.Fatal(err)
		}
	}

	release := make(chan struct{})
	var inFlight atomic.Int32
	newWorker := func(s *Store) *Worker {
		return &Worker{
			Store: s,
			Fetcher: func(ctx context.Context, _ string) (Fetched, error) {
				inFlight.Add(1)
				defer inFlight.Add(-1)
				select {
				case <-release:
				case <-ctx.Done():
				}
				return Fetched{}, context.Canceled
			},
		}
	}

	const runners = 2
	r := startRunner(t, reg, runners, newWorker)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		running, err := st.Jobs("running", 20)
		if err != nil {
			t.Fatal(err)
		}
		if len(running) > runners {
			t.Fatalf("queue reports %d jobs running with %d runners (actually in flight: %d) "+
				"— the claimer is running ahead of its runners",
				len(running), runners, inFlight.Load())
		}
		time.Sleep(50 * time.Millisecond)
	}
	if inFlight.Load() == 0 {
		t.Fatal("nothing ever ran — the test proved nothing")
	}
	close(release)
	r.CutOff()
}

// startRunner starts a Runner on reg with the given runner count and a worker
// factory that cannot fail. The test's cleanup cuts it off and waits for its
// runners, so none outlives the registry.
func startRunner(t *testing.T, reg *Registry, runners int, newWorker func(*Store) *Worker) *Runner {
	t.Helper()
	r := &Runner{
		Stores:    reg,
		NewWorker: func(s *Store) (*Worker, error) { return newWorker(s), nil },
		Runners:   runners,
		Notef:     t.Logf,
	}
	r.Start(context.Background())
	t.Cleanup(func() {
		r.CutOff()
		<-r.Done()
	})
	return r
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for start := time.Now(); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > 10*time.Second {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func jobCount(t *testing.T, st *Store, state string) int {
	t.Helper()
	js, err := st.Jobs(state, 20)
	if err != nil {
		t.Fatal(err)
	}
	return len(js)
}

// A Drain lets the running job finish and claims nothing after it: the job ends
// 'done', and the job behind it stays 'pending' for the next process.
func TestRunnerDrain_RunningJobFinishesAndNothingNewIsClaimed(t *testing.T) {
	reg, err := OpenScopedRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reg.Close() })
	st, err := reg.Get("main")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := st.Enqueue(fmt.Sprintf("file:///notes-%d.md", i), ""); err != nil {
			t.Fatal(err)
		}
	}
	release := make(chan struct{})
	var started atomic.Int32
	d := startRunner(t, reg, 1, func(s *Store) *Worker {
		return &Worker{Store: s, Fetcher: func(ctx context.Context, _ string) (Fetched, error) {
			started.Add(1)
			<-release
			return Fetched{Data: []byte("a short note")}, nil
		}}
	})
	waitFor(t, "the first job to start", func() bool { return started.Load() == 1 })

	drained := make(chan bool)
	go func() { drained <- d.Drain(10 * time.Second) }()
	// Give the claimer a chance to take the second job if it still could.
	time.Sleep(100 * time.Millisecond)
	close(release)
	if !<-drained {
		t.Fatal("drain reported runners still running")
	}
	if n := started.Load(); n != 1 {
		t.Fatalf("%d jobs started; the drain must claim nothing after the stop", n)
	}
	if done, pending := jobCount(t, st, "done"), jobCount(t, st, "pending"); done != 1 || pending != 1 {
		t.Fatalf("done=%d pending=%d, want 1 and 1", done, pending)
	}
}

// A job still running when the grace ends is cancelled and goes back on the
// queue. Before the drain it was cut off by the exit and marked 'error' at the
// next start.
func TestRunnerDrain_JobCutOffAtGraceIsRequeued(t *testing.T) {
	reg, err := OpenScopedRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reg.Close() })
	st, err := reg.Get("main")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Enqueue("file:///scan.pdf", ""); err != nil {
		t.Fatal(err)
	}
	var started atomic.Int32
	d := startRunner(t, reg, 1, func(s *Store) *Worker {
		return &Worker{Store: s, Fetcher: func(ctx context.Context, _ string) (Fetched, error) {
			started.Add(1)
			<-ctx.Done()
			return Fetched{}, ctx.Err()
		}}
	})
	waitFor(t, "the job to start", func() bool { return started.Load() == 1 })

	if !d.Drain(50 * time.Millisecond) {
		t.Fatal("drain reported runners still running after the cut-off")
	}
	if pending, failed := jobCount(t, st, "pending"), jobCount(t, st, "error"); pending != 1 || failed != 0 {
		t.Fatalf("pending=%d error=%d, want the cut-off job back as pending", pending, failed)
	}
}

// A NewWorker that fails leaves the job pending for a later pass, rather than
// running it with no worker or marking it failed.
func TestRunner_FailingNewWorkerLeavesTheJobPending(t *testing.T) {
	reg, err := OpenScopedRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reg.Close() })
	st, err := reg.Get("main")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Enqueue("file:///notes.md", ""); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	r := &Runner{
		Stores: reg,
		NewWorker: func(*Store) (*Worker, error) {
			calls.Add(1)
			return nil, fmt.Errorf("no models configured")
		},
		Runners: 1,
		Notef:   t.Logf,
	}
	r.Start(context.Background())
	t.Cleanup(r.CutOff)
	waitFor(t, "NewWorker to be asked", func() bool { return calls.Load() >= 1 })
	if !r.Drain(10 * time.Second) {
		t.Fatal("drain reported runners still running")
	}
	if pending, failed := jobCount(t, st, "pending"), jobCount(t, st, "error"); pending != 1 || failed != 0 {
		t.Fatalf("pending=%d error=%d, want the job left pending", pending, failed)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("NewWorker called %d times; a failing factory must not spin the queue", n)
	}
}

// The set is read again on every pass: an index created after Start has its
// queue worked.
func TestRunner_WorksAnIndexAddedAfterStart(t *testing.T) {
	reg, err := OpenScopedRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reg.Close() })
	startRunner(t, reg, 2, func(s *Store) *Worker {
		return &Worker{Store: s, Fetcher: func(context.Context, string) (Fetched, error) {
			return Fetched{Data: []byte("a short note")}, nil
		}}
	})
	time.Sleep(100 * time.Millisecond) // the claimer has made a pass with no "late" index
	st, err := reg.Get("late")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Enqueue("file:///late.md", ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the late index's job to finish", func() bool { return jobCount(t, st, "done") == 1 })
}

// The idle wait is the embedder's to shorten: a job enqueued while the claim
// loop sits idle is claimed promptly when IdlePoll is small, not after the
// 500ms the loop used to hardcode.
func TestRunner_ShortIdlePollWakesOnEnqueue(t *testing.T) {
	reg, err := OpenScopedRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reg.Close() })
	st, err := reg.Get("main")
	if err != nil {
		t.Fatal(err)
	}

	release := make(chan struct{})
	closed := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-closed:
		default:
			close(release)
			close(closed)
		}
	})
	var claimedAt atomic.Int64
	r := &Runner{
		Stores: reg,
		NewWorker: func(s *Store) (*Worker, error) {
			return &Worker{Store: s, Fetcher: func(ctx context.Context, _ string) (Fetched, error) {
				claimedAt.Store(time.Now().UnixNano())
				select {
				case <-release:
				case <-ctx.Done():
				}
				return Fetched{Data: []byte("a short note")}, nil
			}}, nil
		},
		Runners:  1,
		Notef:    t.Logf,
		IdlePoll: 20 * time.Millisecond,
	}
	r.Start(context.Background())
	t.Cleanup(func() {
		r.CutOff()
		<-r.Done()
	})

	// Let the loop run its idle pass and go to sleep on the 20ms wait, so the
	// enqueue lands on an idle queue — the case the 500ms poll used to tax.
	time.Sleep(100 * time.Millisecond)
	enqueued := time.Now()
	if _, err := st.Enqueue("file:///notes.md", ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the job to be claimed", func() bool { return claimedAt.Load() != 0 })
	close(closed)
	close(release)
	if el := time.Unix(0, claimedAt.Load()).Sub(enqueued); el > 250*time.Millisecond {
		t.Fatalf("job enqueued to an idle queue waited %s to be claimed — "+
			"IdlePoll=20ms was not honored", el)
	}
}

// The composition an in-process embedder's tests need: a job wait costs the
// work time, not up to 500ms of idle poll. Worker fetch timestamps
// enqueue-to-start; with a short IdlePoll the wait must be bounded by the work
// itself.
func TestRunner_JobWaitWithoutPollTax(t *testing.T) {
	reg, err := OpenScopedRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reg.Close() })
	st, err := reg.Get("main")
	if err != nil {
		t.Fatal(err)
	}
	// Only job 1 is queued before Start. Job 2 must be enqueued WHILE THE CLAIM
	// LOOP SITS IDLE: with the queue non-empty, the loop claims job 2 the moment
	// job 1's runner returns its token, never taking the idle branch, and the
	// gap between starts measures work time under any poll interval — 20ms and
	// 500ms alike — so the test could not fail.
	if _, err := st.Enqueue("file:///notes-0.md", ""); err != nil {
		t.Fatal(err)
	}

	const work = 80 * time.Millisecond
	var starts [2]time.Time
	var next atomic.Int32
	r := &Runner{
		Stores: reg,
		NewWorker: func(s *Store) (*Worker, error) {
			return &Worker{Store: s, Fetcher: func(ctx context.Context, _ string) (Fetched, error) {
				i := int(next.Add(1)) - 1
				if i < len(starts) {
					starts[i] = time.Now()
				}
				select {
				case <-time.After(work):
				case <-ctx.Done():
				}
				return Fetched{Data: []byte("a short note")}, nil
			}}, nil
		},
		Runners:  1,
		Notef:    t.Logf,
		IdlePoll: 20 * time.Millisecond,
	}
	r.Start(context.Background())
	t.Cleanup(func() {
		r.CutOff()
		<-r.Done()
	})

	// After job 1's work the queue is empty and the loop takes its idle branch.
	// Wait past the loop's own empty-check (it happens the moment job 1's runner
	// returns its token, microseconds after the done row lands) before enqueueing
	// job 2, so the enqueue lands on a sleeping loop under any configuration.
	waitFor(t, "job 1 to finish", func() bool { return jobCount(t, st, "done") == 1 })
	time.Sleep(50 * time.Millisecond)
	if _, err := st.Enqueue("file:///notes-1.md", ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "both jobs to finish", func() bool { return jobCount(t, st, "done") == 2 })

	// One runner, so job 2 starts after job 1 ends. The gap between starts is
	// job 1's work plus the done-detection delay plus the enqueue delay plus ONE
	// idle-poll wake: work + ~60ms + one poll tick. A 500ms poll tax would widen
	// the gap to ~580ms; the configured 20ms keeps it inside work + margin.
	if gap := starts[1].Sub(starts[0]); gap > work+250*time.Millisecond {
		t.Fatalf("second job started %s after the first for %s of work — "+
			"the wait carries poll tax, not work time", gap, work)
	}
}

// Zero IdlePoll resolves to the 500ms default — the interval the loop always
// used — and the queue works as before.
func TestRunner_DefaultIdlePollUnchanged(t *testing.T) {
	if DefaultIdlePoll != 500*time.Millisecond {
		t.Fatalf("DefaultIdlePoll = %s, want 500ms", DefaultIdlePoll)
	}
	if got := (&Runner{}).idlePoll(); got != DefaultIdlePoll {
		t.Fatalf("zero IdlePoll resolved to %s, want %s", got, DefaultIdlePoll)
	}
	if got := (&Runner{IdlePoll: -time.Second}).idlePoll(); got != DefaultIdlePoll {
		t.Fatalf("negative IdlePoll resolved to %s, want %s", got, DefaultIdlePoll)
	}
	if got := (&Runner{IdlePoll: 20 * time.Millisecond}).idlePoll(); got != 20*time.Millisecond {
		t.Fatalf("IdlePoll=20ms resolved to %s", got)
	}

	// Behavior otherwise unchanged: a job on the default queue is claimed and
	// finished by a Runner that asked for nothing.
	reg, err := OpenScopedRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reg.Close() })
	st, err := reg.Get("main")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Enqueue("file:///notes.md", ""); err != nil {
		t.Fatal(err)
	}
	startRunner(t, reg, 1, func(s *Store) *Worker {
		return &Worker{Store: s, Fetcher: func(ctx context.Context, _ string) (Fetched, error) {
			return Fetched{Data: []byte("a short note")}, nil
		}}
	})
	waitFor(t, "the job to finish", func() bool { return jobCount(t, st, "done") == 1 })
}

// Drain before Start has nothing to wait for.
func TestRunnerDrain_BeforeStartReturns(t *testing.T) {
	if !(&Runner{}).Drain(time.Hour) {
		t.Fatal("Drain before Start reported runners still running")
	}
}

// Done closes only after the caption loop and its in-flight drains have
// returned, so a caller that closes stores after Done never closes one under a
// caption call.
func TestRunnerDone_WaitsForCaptionDrain(t *testing.T) {
	reg, err := OpenScopedRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reg.Close() })
	st, err := reg.Get("main")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.EnqueueIdentity("file:///notes.md", false); err != nil {
		t.Fatal(err)
	}
	var started atomic.Int32
	release := make(chan struct{})
	r := &Runner{
		Stores:    reg,
		NewWorker: func(s *Store) (*Worker, error) { return nil, fmt.Errorf("no ingest") },
		Runners:   1,
		Notef:     t.Logf,
		Logf:      t.Logf,
		// A fake caption call: blocks until its context is cancelled, then
		// lingers until released, as a slow cancellation would.
		drainIdentity: func(ctx context.Context, _ *Store, _ int) (int, error) {
			started.Add(1)
			<-ctx.Done()
			<-release
			return 0, ctx.Err()
		},
	}
	r.Start(context.Background())
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
		r.CutOff()
		<-r.Done()
	})
	waitFor(t, "the caption drain to start", func() bool { return started.Load() >= 1 })

	r.CutOff()
	select {
	case <-r.Done():
		t.Fatal("Done closed while a caption drain was still running")
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	select {
	case <-r.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("Done did not close after the caption drain returned")
	}
}

// Drain reports success only when the caption loop has returned too.
func TestRunnerDrain_WaitsForCaptionDrain(t *testing.T) {
	reg, err := OpenScopedRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reg.Close() })
	st, err := reg.Get("main")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.EnqueueIdentity("file:///notes.md", false); err != nil {
		t.Fatal(err)
	}
	var started atomic.Int32
	r := &Runner{
		Stores:    reg,
		NewWorker: func(s *Store) (*Worker, error) { return nil, fmt.Errorf("no ingest") },
		Runners:   1,
		Notef:     t.Logf,
		Logf:      t.Logf,
		drainIdentity: func(ctx context.Context, _ *Store, _ int) (int, error) {
			started.Add(1)
			<-ctx.Done()
			return 0, ctx.Err()
		},
	}
	r.Start(context.Background())
	waitFor(t, "the caption drain to start", func() bool { return started.Load() >= 1 })
	if !r.Drain(10 * time.Second) {
		t.Fatal("Drain reported runners still running")
	}
	select {
	case <-r.Done():
	default:
		t.Fatal("Drain returned true but Done is open")
	}
}

// The daemon's drain path, not the worker's: runIdentity without a
// drainIdentity override, over a stale (or current) index About, a queued
// identity job and a stubbed identifier. Returns the captured Runner.Logf
// lines once the drain's "done" line has been logged — which only follows
// Drain's refreshAbout, so an About notice owed by that drain is already
// logged (or, with OnAbout unset, already lost) by then.
func drainIdentityViaRunner(t *testing.T, docs, aboutDocs int, tagAll bool) []string {
	t.Helper()
	reg, err := OpenScopedRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reg.Close() })
	st, err := reg.Get("main")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < docs; i++ {
		path := fmt.Sprintf("/corpus/scan_%03d.pdf", i)
		if err := st.Ingest(context.Background(), Document{
			Path:      path,
			Title:     path,
			Fragments: []Fragment{{Page: 1, Ord: 0, Text: psaText}},
		}); err != nil {
			t.Fatal(err)
		}
		if i == 0 || tagAll {
			tagged(t, st, fmt.Sprintf("/corpus/scan_%03d.pdf", i), "agreement",
				[]string{"lead paint"}, []string{"reference"})
		}
	}
	if err := st.SetMeta(metaIndexAbout, "An index about the corpus as it stood.", 1); err != nil {
		t.Fatal(err)
	}
	if err := st.SetMeta(metaIndexAboutDocs, strconv.Itoa(aboutDocs), 1); err != nil {
		t.Fatal(err)
	}
	if _, stale, err := st.IndexAbout(); err != nil || stale != (aboutDocs != docs) {
		t.Fatalf("premise: IndexAbout stale=%v err=%v — want stale=%v (About written from %d of %d documents)",
			stale, err, aboutDocs != docs, aboutDocs, docs)
	}
	if n, err := st.EnqueueMissingIdentities(false); err != nil || n != docs {
		t.Fatalf("queued %d, %v — want %d", n, err, docs)
	}
	st.SetIdentifier(NewIdentifier(&countingChatter{}, "m"))

	var mu sync.Mutex
	var logs []string
	r := &Runner{
		Stores:        reg,
		IdentitySlots: 2,
		Logf: func(format string, args ...any) {
			mu.Lock()
			logs = append(logs, fmt.Sprintf(format, args...))
			mu.Unlock()
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		r.runIdentity(ctx)
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		mu.Lock()
		done := false
		for _, line := range logs {
			if strings.HasPrefix(line, "raglit: identity queue main:") && strings.HasSuffix(line, " done") {
				done = true
			}
		}
		mu.Unlock()
		if done {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			<-returned
			t.Fatalf("no identity drain completed; logs: %q", logs)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-returned:
	case <-time.After(10 * time.Second):
		t.Fatal("runIdentity did not return after cancellation")
	}
	mu.Lock()
	defer mu.Unlock()
	return append([]string(nil), logs...)
}

// A stale index About is regenerated by the daemon's own drain, and the
// notice reaches Runner.Logf naming the index. With OnAbout unset at the
// construction site the drain still completes but no such line appears.
// This drives runIdentity's default drain, which is the only production
// IdentityWorker construction site.
func TestRunIdentity_LogsIndexAboutNotice(t *testing.T) {
	t.Run("regenerated", func(t *testing.T) {
		logs := drainIdentityViaRunner(t, 3, 1, false)
		var about []string
		for _, line := range logs {
			if strings.Contains(line, "index About") {
				about = append(about, line)
			}
		}
		if len(about) != 1 {
			t.Fatalf("About log lines = %q, want exactly one; all logs: %q", about, logs)
		}
		if !strings.HasPrefix(about[0], "raglit: identity queue main:") ||
			!strings.Contains(about[0], "regenerated the index About") {
			t.Fatalf("About line = %q, want it to name the index and say the index About was regenerated", about[0])
		}
	})

	// A current About owes no notice: the empty notice must log nothing.
	t.Run("current", func(t *testing.T) {
		logs := drainIdentityViaRunner(t, 2, 2, true)
		for _, line := range logs {
			if strings.Contains(line, "index About") {
				t.Fatalf("current About logged %q; want no About line; all logs: %q", line, logs)
			}
		}
	})
}

func TestRunIdentity_ConvergesMixedCorpusOnConfiguredModel(t *testing.T) {
	reg, err := OpenScopedRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reg.Close() })
	st, err := reg.Get("main")
	if err != nil {
		t.Fatal(err)
	}
	paths := []string{"/corpus/scan_000.pdf", "/corpus/scan_001.pdf", "/corpus/scan_002.pdf", "/corpus/scan_003.pdf"}
	for _, p := range paths {
		if err := st.Ingest(context.Background(), Document{
			Path: p, Title: p, Fragments: []Fragment{{Page: 1, Ord: 0, Text: psaText}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	setCaptionModel(t, st, paths[0], IdentityByMachine, "model-a")
	setCaptionModel(t, st, paths[1], IdentityByMachine, "model-b")
	setCaptionModel(t, st, paths[2], IdentityByPerson, "carl")
	setCaptionModel(t, st, paths[3], IdentityByMachine, "model-a")
	if err := st.SetMeta(metaIndexAbout, "An index about the corpus as it stood.", 1); err != nil {
		t.Fatal(err)
	}
	if err := st.SetMeta(metaIndexAboutDocs, strconv.Itoa(len(paths)), 1); err != nil {
		t.Fatal(err)
	}
	c := &countingChatter{}
	st.SetIdentifier(NewIdentifier(c, "model-b"))
	r := &Runner{Stores: reg, IdentitySlots: 2, Logf: t.Logf}
	ctx, cancel := context.WithCancel(context.Background())
	returned := make(chan struct{})
	go func() { defer close(returned); r.runIdentity(ctx) }()
	defer func() { cancel(); <-returned }()

	waitFor(t, "the stale-model documents to converge on model-b", func() bool {
		for _, p := range []string{paths[0], paths[3]} {
			id, err := st.DocumentIdentity(p)
			if err != nil || id.Model != "model-b" || id.Source != IdentityByMachine {
				return false
			}
		}
		return true
	})
	c.mu.Lock()
	calls := c.calls
	c.mu.Unlock()
	if calls != 2 {
		t.Fatalf("model calls = %d — want exactly 2 (the two model-a documents)", calls)
	}
	if id, _ := st.DocumentIdentity(paths[1]); id.Model != "model-b" {
		t.Errorf("matching document model = %q, want model-b untouched", id.Model)
	}
	if id, _ := st.DocumentIdentity(paths[2]); !id.ByPerson() || id.Model != "carl" {
		t.Errorf("person's caption = %+v — want it left alone", id)
	}
}
