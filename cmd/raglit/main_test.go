package main

import (
	"os"
	"strings"
	"testing"
)

func TestRunIndexFreshNamesIngestFlag(t *testing.T) {
	tmp, err := os.CreateTemp(t.TempDir(), "doc-*.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tmp.WriteString("hello\n"); err != nil {
		t.Fatal(err)
	}
	if err := tmp.Close(); err != nil {
		t.Fatal(err)
	}

	for _, args := range [][]string{
		{"--fresh", tmp.Name()},
		{"--fresh=true", tmp.Name()},
		{"--fresh=false", tmp.Name()},
		{tmp.Name(), "--fresh"},
	} {
		err := runIndex(args)
		if err == nil {
			t.Fatalf("runIndex(%v) = nil, want error naming raglit ingest --fresh", args)
		}
		if !strings.Contains(err.Error(), "raglit ingest --fresh") {
			t.Fatalf("runIndex(%v) error = %q, want it to name raglit ingest --fresh", args, err)
		}
	}

	// Control: without --fresh, the pre-existing behaviour is unchanged —
	// no args still reports that no files/dirs were given.
	if err := runIndex(nil); err == nil || !strings.Contains(err.Error(), "no files/dirs given") {
		t.Fatalf("runIndex(nil) = %v, want \"no files/dirs given\" error", err)
	}

	// A bare --fresh after the -- terminator is a positional, not a flag:
	// it falls through to the file lookup, not the ingest hint.
	if err := runIndex([]string{"--", "--fresh"}); err == nil || strings.Contains(err.Error(), "raglit ingest --fresh") {
		t.Fatalf("runIndex([-- --fresh]) = %v, want a file lookup error, not the ingest hint", err)
	}
}
