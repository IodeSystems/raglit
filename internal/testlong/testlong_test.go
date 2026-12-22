package testlong

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeTB is a recording testing.TB: Logf appends the formatted line,
// Fatalf records the call without stopping (Declare must not emit a
// declaration after a fatal, which the blank test asserts). testing.TB
// has an unexported method, so it cannot be implemented from scratch:
// embed the interface (nil; only the overridden methods are called) and
// override the ones Declare/Total/Step use.
type fakeTB struct {
	testing.TB
	mu         sync.Mutex
	logs       []string
	times      []time.Duration
	now        time.Duration
	fatalCalls int
	fatals     []string
}

func (f *fakeTB) Helper() {}
func (f *fakeTB) Logf(format string, a ...any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logs = append(f.logs, fmt.Sprintf(format, a...))
	f.times = append(f.times, f.now)
}
func (f *fakeTB) Fatalf(format string, a ...any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fatalCalls++
	f.fatals = append(f.fatals, fmt.Sprintf(format, a...))
}

// advance moves the fake clock forward without sleeping, so a test can
// simulate work that runs past the OverBudget threshold.
func (f *fakeTB) advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now += d
}

func parseMarker(t *testing.T, line, prefix string) (string, json.RawMessage) {
	t.Helper()
	if !strings.HasPrefix(line, prefix+" ") {
		t.Fatalf("line %q does not start with %q", line, prefix+" ")
	}
	return prefix, json.RawMessage(strings.TrimPrefix(line, prefix+" "))
}

func TestDeclareAndProgressEmitAw4Markers(t *testing.T) {
	fake := &fakeTB{}
	p := Declare(fake, "runs the full suite in two worktrees", "worktrees")
	p.Total(3)
	p.Step(1)
	p.Step(1)
	p.Step(1)

	// The counters are int64, as the harness shape requires.
	var done, expected int64 = p.Done(), p.Expected()
	if done != 3 || expected != 3 {
		t.Fatalf("Done()=%d Expected()=%d, want 3 and 3", done, expected)
	}
	if len(fake.logs) != 5 {
		t.Fatalf("got %d log lines, want 5 (declaration, total, 3 steps): %q", len(fake.logs), fake.logs)
	}
	if fake.fatalCalls != 0 {
		t.Fatalf("unexpected Fatalf calls: %q", fake.fatals)
	}

	_, declJSON := parseMarker(t, fake.logs[0], "aw4-long-test")
	var decl declaration
	if err := json.Unmarshal(declJSON, &decl); err != nil {
		t.Fatalf("first line is not valid aw4-long-test JSON: %v: %q", err, fake.logs[0])
	}
	if decl.Reason != "runs the full suite in two worktrees" || decl.Unit != "worktrees" {
		t.Fatalf("declaration = %+v, want reason/unit as declared", decl)
	}
	// The declaration carries exactly the harness fields, in harness order.
	if string(declJSON) != `{"reason":"runs the full suite in two worktrees","unit":"worktrees"}` {
		t.Fatalf("declaration JSON = %s", declJSON)
	}

	// Total reports progress at n=0 against the new total.
	_, totalJSON := parseMarker(t, fake.logs[1], "aw4-progress")
	var total progressReport
	if err := json.Unmarshal(totalJSON, &total); err != nil {
		t.Fatalf("second line is not valid aw4-progress JSON: %v: %q", err, fake.logs[1])
	}
	if total.N != 0 || total.Total != 3 || total.Unit != "worktrees" {
		t.Fatalf("Total progress = %+v, want n=0 total=3 unit=worktrees", total)
	}

	// The final line reports every unit complete.
	_, finalJSON := parseMarker(t, fake.logs[len(fake.logs)-1], "aw4-progress")
	var final progressReport
	if err := json.Unmarshal(finalJSON, &final); err != nil {
		t.Fatalf("final line is not valid aw4-progress JSON: %v: %q", err, fake.logs[len(fake.logs)-1])
	}
	if final.N != 3 || final.Total != 3 || final.Unit != "worktrees" {
		t.Fatalf("final progress = %+v, want n=3 total=3 unit=worktrees", final)
	}
	if string(finalJSON) != `{"n":3,"total":3,"unit":"worktrees"}` {
		t.Fatalf("final progress JSON = %s", finalJSON)
	}
}

func TestDeclareBlankReasonOrUnitIsFatal(t *testing.T) {
	cases := []struct {
		name   string
		reason string
		unit   string
	}{
		{"empty reason", "", "units"},
		{"blank reason", "   ", "units"},
		{"empty unit", "does long work", ""},
		{"blank unit", "does long work", " \t "},
		{"both blank", " ", " "},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeTB{}
			Declare(fake, tc.reason, tc.unit)
			if fake.fatalCalls != 1 {
				t.Fatalf("Fatalf called %d times, want 1: %q", fake.fatalCalls, fake.fatals)
			}
			if len(fake.logs) != 0 {
				t.Fatalf("blank declaration emitted log lines: %q", fake.logs)
			}
		})
	}
}

func TestProgressCountsStepsConcurrently(t *testing.T) {
	p := Declare(t, "exercises concurrent Step callers", "units")
	p.Total(4)
	if p.Expected() != 4 {
		t.Fatalf("Expected() = %d, want 4", p.Expected())
	}

	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.Step(1)
		}()
	}
	wg.Wait()

	if p.Done() != 4 {
		t.Fatalf("Done() = %d, want 4", p.Done())
	}
}

// TestOverBudgetIsDiscriminatedByDeclarationBefore120s discriminates the
// runner's OverBudget path: aw4's longwatch spares a test only when a
// declaration marker was seen before the test ran past 120s
// (declared==nil && took>120s fires OverBudget). The fake clock simulates
// 121s of work with no sleep, so the test fails if Declare defers its
// marker past the threshold, if Step stops emitting progress, or if the
// declaration is emitted after the progress it is meant to spare.
func TestOverBudgetIsDiscriminatedByDeclarationBefore120s(t *testing.T) {
	const overBudget = 120 * time.Second
	const pastOverBudget = overBudget + time.Second // 121s, simulated

	t.Run("declared at t=0 then progress past 120s", func(t *testing.T) {
		fake := &fakeTB{}
		p := Declare(fake, "runs the full suite in two worktrees", "worktrees")
		fake.advance(pastOverBudget)
		p.Total(2)
		p.Step(1)
		p.Step(1)

		if len(fake.logs) != 4 || len(fake.times) != 4 {
			t.Fatalf("got %d log lines at times %v, want 4 (declaration, total, 2 steps): %q",
				len(fake.logs), fake.times, fake.logs)
		}
		if fake.fatalCalls != 0 {
			t.Fatalf("unexpected Fatalf calls: %q", fake.fatals)
		}
		// The declaration must be the first line, recorded at simulated
		// t=0 -- strictly before the 120s mark. A deferred declaration
		// would carry a time >= pastOverBudget and fail here.
		if fake.times[0] != 0 || fake.times[0] >= overBudget {
			t.Fatalf("declaration recorded at simulated %v, want 0 (before %v)", fake.times[0], overBudget)
		}
		_, declJSON := parseMarker(t, fake.logs[0], "aw4-long-test")
		var decl declaration
		if err := json.Unmarshal(declJSON, &decl); err != nil {
			t.Fatalf("first line is not valid aw4-long-test JSON: %v: %q", err, fake.logs[0])
		}
		if decl.Reason != "runs the full suite in two worktrees" || decl.Unit != "worktrees" {
			t.Fatalf("declaration = %+v, want reason/unit as declared", decl)
		}
		// Progress follows the declaration and is recorded after the
		// simulated clock crossed the threshold.
		for i := 1; i < len(fake.logs); i++ {
			if !strings.HasPrefix(fake.logs[i], "aw4-progress ") {
				t.Fatalf("line %d = %q, want aw4-progress after the declaration", i, fake.logs[i])
			}
			if fake.times[i] < pastOverBudget {
				t.Fatalf("progress line %d recorded at simulated %v, want >= %v", i, fake.times[i], pastOverBudget)
			}
		}
		_, finalJSON := parseMarker(t, fake.logs[len(fake.logs)-1], "aw4-progress")
		var final progressReport
		if err := json.Unmarshal(finalJSON, &final); err != nil {
			t.Fatalf("final line is not valid aw4-progress JSON: %v: %q", err, fake.logs[len(fake.logs)-1])
		}
		if final.N != 2 || final.Total != 2 || final.Unit != "worktrees" {
			t.Fatalf("final progress = %+v, want n=2 total=2 unit=worktrees", final)
		}
	})

	t.Run("undeclared past 120s emits no marker", func(t *testing.T) {
		fake := &fakeTB{}
		// 121s of simulated work with no Declare: nothing for the runner
		// to see, so declared stays nil and OverBudget fires.
		fake.advance(pastOverBudget)

		if len(fake.logs) != 0 || len(fake.times) != 0 {
			t.Fatalf("undeclared test emitted %d marker lines at times %v, want none: %q",
				len(fake.logs), fake.times, fake.logs)
		}
		if fake.fatalCalls != 0 {
			t.Fatalf("unexpected Fatalf calls: %q", fake.fatals)
		}
	})
}
