package testlong

import (
	"sync"
	"testing"
)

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
