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
// test from a hung one. The runner recognises only the aw4-* JSON marker
// lines emitted through t.Logf -- a human-readable line is dropped:
//
//	Declare emits: aw4-long-test {"reason":..., "unit":...}
//	Total and Step emit: aw4-progress {"n":..., "total":..., "unit":...}
//
// Declaring a test long does not make it pass; the test still has to
// finish and assert what it asserts.
package testlong

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
)

// declaration is the JSON payload of an aw4-long-test marker line.
type declaration struct {
	Reason string `json:"reason"`
	Unit   string `json:"unit"`
}

// progressReport is the JSON payload of an aw4-progress marker line.
type progressReport struct {
	N     int64  `json:"n"`
	Total int64  `json:"total"`
	Unit  string `json:"unit"`
}

// Progress tracks completion of a declared long-running test.
type Progress struct {
	tb   testing.TB
	unit string

	mu    sync.Mutex
	total int64
	done  int64
}

// Declare marks tb as a long-running test. reason states, in one line,
// what makes the test long; unit names what Total and Step count (for
// example "worktrees" or "packages"). Both are required and must be
// non-blank after trimming: a declaration without a reason is not a
// reason to exceed the budget.
func Declare(tb testing.TB, reason, unit string) *Progress {
	tb.Helper()
	reason = strings.TrimSpace(reason)
	unit = strings.TrimSpace(unit)
	if reason == "" || unit == "" {
		tb.Fatalf("testlong.Declare requires a non-blank reason and a progress unit")
		return &Progress{tb: tb, unit: unit}
	}
	p := &Progress{tb: tb, unit: unit}
	payload, err := json.Marshal(declaration{Reason: reason, Unit: unit})
	if err == nil {
		tb.Logf("aw4-long-test %s", payload)
	}
	return p
}

// Total sets the number of units of work the test will complete and
// reports progress at n=0 against that total. It returns p so calls can
// be chained, though the bare statement form p.Total(n) is the usual use.
func (p *Progress) Total(n int64) *Progress {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.total = n
	p.reportLocked()
	return p
}

// Step reports that n more units of work have completed. It is safe to
// call from goroutines: the test's worktrees run concurrently and each
// reports its own completion.
func (p *Progress) Step(n int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.done += n
	p.reportLocked()
}

// reportLocked emits the aw4-progress marker for the current state.
// The caller must hold p.mu, so concurrent Step callers emit lines in
// completion order.
func (p *Progress) reportLocked() {
	payload, err := json.Marshal(progressReport{N: p.done, Total: p.total, Unit: p.unit})
	if err != nil {
		return
	}
	p.tb.Logf("aw4-progress %s", payload)
}

// Done returns how many units Step has reported so far.
func (p *Progress) Done() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.done
}

// Expected returns the total set by Total, or 0 if Total was not called.
func (p *Progress) Expected() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.total
}
