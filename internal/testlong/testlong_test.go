package testlong

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
)

// fakeTB is a recording testing.TB: Logf appends the formatted line,
// Fatalf records the call without stopping (Declare must not emit a
// declaration after a fatal, which the blank test asserts). testing.TB
// has an unexported method, so it cannot be implemented from scratch:
// embed the interface (nil; only the overridden methods are called) and
// override the ones Declare/Total/Step use.
type fakeTB struct {
	testing.TB
	logs       []string
	fatalCalls int
	fatals     []string
}

func (f *fakeTB) Helper()                      {}
func (f *fakeTB) Logf(format string, a ...any) { f.logs = append(f.logs, fmt.Sprintf(format, a...)) }
func (f *fakeTB) Fatalf(format string, a ...any) {
	f.fatalCalls++
	f.fatals = append(f.fatals, fmt.Sprintf(format, a...))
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
