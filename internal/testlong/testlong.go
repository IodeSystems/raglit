// Package testlong declares tests that legitimately run longer than the
// per-test budget and reports their progress as they run.
//
// A test that needs more than the budget must declare itself in its own
// body, with a reason and a progress unit, before doing the long work:
//
//	p := testlong.Declare(t, "runs the full suite in two worktrees", "worktrees")
//	p.Total(2)
//	// ... as each unit of work completes:
//	p.Step(1)
//
// The declaration is what lets a test runner tell a slow-but-progressing
// test from a hung one: Step reports, through t.Log, how much of the
// declared total has completed. Declaring a test long does not make it
// pass; the test still has to finish and assert what it asserts.
package testlong

import (
	"sync"
	"testing"
)

// Progress tracks completion of a declared long-running test.
type Progress struct {
	t    *testing.T
	unit string

	mu    sync.Mutex
	total int
	done  int
}

// Declare marks t as a long-running test. why states, in one line, what
// makes the test long; unit names what Total and Step count (for example
// "worktrees" or "packages"). Both are required: a declaration without a
// reason is not a reason to exceed the budget.
func Declare(t *testing.T, why, unit string) *Progress {
	t.Helper()
	if why == "" || unit == "" {
		t.Fatalf("testlong.Declare requires a reason and a progress unit")
	}
	p := &Progress{t: t, unit: unit}
	t.Logf("testlong: %s (progress unit: %s)", why, unit)
	return p
}

// Total sets the number of units of work the test will complete. It
// returns p so calls can be chained, though the bare statement form
// p.Total(n) is the usual use.
func (p *Progress) Total(n int) *Progress {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.total = n
	p.t.Logf("testlong: total %d %s", n, p.unit)
	return p
}

// Step reports that n more units of work have completed. It is safe to
// call from goroutines: the test's worktrees run concurrently and each
// reports its own completion.
func (p *Progress) Step(n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.done += n
	p.t.Logf("testlong: %d/%d %s complete", p.done, p.total, p.unit)
}

// Done returns how many units Step has reported so far.
func (p *Progress) Done() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.done
}

// Expected returns the total set by Total, or 0 if Total was not called.
func (p *Progress) Expected() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.total
}
