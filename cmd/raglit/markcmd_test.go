package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iodesystems/raglit"
)

// captureMarkStdout runs fn with os.Stdout redirected and returns what it wrote.
func captureMarkStdout(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	runErr := fn()
	_ = w.Close()
	os.Stdout = old
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(out), runErr
}

func TestMarkRecordsSeenInAndAfterInTheGivenDirection(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".raglit"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)

	// Absence case first: nothing is ruled on yet.
	js, err := openJudgements()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := js.Relation("exhibit.pdf", "bundle.pdf"); err != nil || ok {
		t.Fatalf("before any mark: Relation = ok %v, err %v; want unruled", ok, err)
	}
	if rels, err := js.Relations(); err != nil || len(rels) != 0 {
		t.Fatalf("before any mark: Relations = %v, err %v; want none", rels, err)
	}
	js.Close()

	// Both pairs are given with A alphabetically AFTER B, so a store that
	// canonicalised (sorted) the pair would visibly swap the ruling.
	out, err := captureMarkStdout(t, func() error {
		return runMark([]string{"--by", "tester", "exhibit.pdf", "bundle.pdf", "seen-in"})
	})
	if err != nil {
		t.Fatalf("mark seen-in: %v", err)
	}
	if !strings.Contains(out, "exhibit.pdf seen-in bundle.pdf") {
		t.Fatalf("mark seen-in output = %q; want directional 'exhibit.pdf seen-in bundle.pdf'", out)
	}

	out, err = captureMarkStdout(t, func() error {
		return runMark([]string{"--by", "tester", "part2.pdf", "part1.pdf", "after"})
	})
	if err != nil {
		t.Fatalf("mark after: %v", err)
	}
	if !strings.Contains(out, "part2.pdf after part1.pdf") {
		t.Fatalf("mark after output = %q; want directional 'part2.pdf after part1.pdf'", out)
	}

	// Reopen from the trail: direction survives a fresh read, and lookup
	// finds each ruling from either order without flipping it.
	js, err = openJudgements()
	if err != nil {
		t.Fatal(err)
	}
	defer js.Close()

	if m, ok, err := js.Relation("bundle.pdf", "exhibit.pdf"); err != nil || !ok ||
		m.A != "exhibit.pdf" || m.B != "bundle.pdf" || m.Kind != raglit.MarkSeenIn {
		t.Fatalf("Relation(bundle, exhibit) = %+v, ok %v, err %v; want exhibit seen-in bundle", m, ok, err)
	}
	if m, ok, err := js.Relation("part1.pdf", "part2.pdf"); err != nil || !ok ||
		m.A != "part2.pdf" || m.B != "part1.pdf" || m.Kind != raglit.MarkAfter {
		t.Fatalf("Relation(part1, part2) = %+v, ok %v, err %v; want part2 after part1", m, ok, err)
	}
	rels, err := js.Relations()
	if err != nil || len(rels) != 2 {
		t.Fatalf("Relations = %v, err %v; want the 2 rulings", rels, err)
	}
	for _, m := range rels {
		switch m.Kind {
		case raglit.MarkSeenIn:
			if m.A != "exhibit.pdf" || m.B != "bundle.pdf" {
				t.Errorf("Relations seen-in = %+v; direction lost", m)
			}
		case raglit.MarkAfter:
			if m.A != "part2.pdf" || m.B != "part1.pdf" {
				t.Errorf("Relations after = %+v; direction lost", m)
			}
		default:
			t.Errorf("unexpected ruling in Relations: %+v", m)
		}
	}

	// marks display (plain and --json) shows the same direction.
	out, err = captureMarkStdout(t, func() error { return runMarks(nil) })
	if err != nil {
		t.Fatalf("marks: %v", err)
	}
	for _, want := range []string{"exhibit.pdf seen-in bundle.pdf", "part2.pdf after part1.pdf"} {
		if !strings.Contains(out, want) {
			t.Fatalf("marks output = %q; want %q", out, want)
		}
	}
	out, err = captureMarkStdout(t, func() error { return runMarks([]string{"--json"}) })
	if err != nil {
		t.Fatalf("marks --json: %v", err)
	}
	for _, want := range []string{`"a": "exhibit.pdf"`, `"b": "bundle.pdf"`, `"kind": "seen-in"`,
		`"a": "part2.pdf"`, `"b": "part1.pdf"`, `"kind": "after"`} {
		if !strings.Contains(out, want) {
			t.Fatalf("marks --json = %q; want %q", out, want)
		}
	}

	// Validation: --locator stays corrected-by/invalidated-by only, and a
	// rejected seen-in records nothing.
	if _, err := captureMarkStdout(t, func() error {
		return runMark([]string{"--locator", "page:1", "new.pdf", "other.pdf", "seen-in"})
	}); err == nil || !strings.Contains(err.Error(), "--locator is for corrected-by and invalidated-by") {
		t.Fatalf("mark seen-in --locator err = %v; want --locator rejection", err)
	}
	if _, ok, err := js.Relation("new.pdf", "other.pdf"); err != nil || ok {
		t.Fatalf("rejected seen-in was recorded: ok %v, err %v", ok, err)
	}
	if _, err := captureMarkStdout(t, func() error {
		return runMark([]string{"new.pdf", "other.pdf", "bogus"})
	}); err == nil {
		t.Fatal("mark with unknown kind succeeded; want error")
	}
}
