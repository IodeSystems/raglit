package raglit

import (
	"context"
	"testing"
)

// Retained person-made readings are gated by the content_hash recorded at
// removal. Setup shared by both scenarios: a document with a machine and a
// person-made reading on page 1, a machine-only page 2, and a non-'corrected'
// person-made reading on page 3, removed after hash-v1.
func retainedDoc(t *testing.T, s *Store, ctx context.Context, path string) {
	t.Helper()
	must(t, s.Ingest(ctx, Document{Path: path, Title: "R", Fragments: []Fragment{
		{Page: 1, Text: "machine page one"}, {Page: 2, Text: "machine page two"}, {Page: 3, Text: "machine page three"}}}))
	must(t, s.SetDocumentHash(path, "hash-v1"))
	add := func(r PageReading) { must(t, s.AddPageReading(ctx, r)) }
	add(PageReading{Doc: path, Page: 1, Text: "machine read", Source: "machine", Engine: "vision"})
	add(PageReading{Doc: path, Page: 1, Text: "person corrected one", Source: "corrected", By: "carl", Note: "read at 200%"})
	add(PageReading{Doc: path, Page: 2, Text: "machine only", Source: "machine"})
	add(PageReading{Doc: path, Page: 3, Text: "machine read three", Source: "machine"})
	add(PageReading{Doc: path, Page: 3, Text: "person made three", Source: "person", By: "carl"})
	must(t, s.DeleteDocument(path))
	// A person-made reading made after removal, never retained (no stamp):
	// the hash gate must leave it alone.
	add(PageReading{Doc: path, Page: 4, Text: "made after removal", Source: "corrected", By: "carl"})
}

func reingest(t *testing.T, s *Store, ctx context.Context, path, hash string) {
	t.Helper()
	must(t, s.Ingest(ctx, Document{Path: path, Title: "R", Fragments: []Fragment{
		{Page: 1, Text: "new machine page one"}, {Page: 2, Text: "new machine page two"}, {Page: 3, Text: "new machine page three"}}}))
	must(t, s.SetDocumentHash(path, hash))
	if got, err := s.DocumentHash(path); err != nil || got != hash {
		t.Fatalf("DocumentHash = %q, %v, want %q", got, err, hash)
	}
}

func TestRetainedReadings_InvalidatedOnHashChange(t *testing.T) {
	ctx := context.Background()
	s := openMem(t)
	const path = "file:///reingest-changed.pdf"
	retainedDoc(t, s, ctx, path)

	reingest(t, s, ctx, path, "hash-v2")

	active, err := s.ActiveReadings(ctx, path)
	must(t, err)
	if _, ok := active[1]; ok {
		t.Fatalf("page 1 person reading still applied after hash change: %+v", active[1])
	}
	if _, ok := active[3]; ok {
		t.Fatalf("page 3 person reading still applied after hash change: %+v", active[3])
	}
	if a := active[4]; a.Text != "made after removal" {
		t.Fatalf("unstamped post-removal reading gated: active = %+v, want made after removal", active)
	}
	// Invalidation keeps history: the retained rows remain, inactive.
	got, err := s.PageReadings(ctx, path, 1)
	must(t, err)
	if len(got) != 1 || got[0].Text != "person corrected one" || got[0].Active {
		t.Fatalf("page 1 readings = %+v, want the retained row, inactive", got)
	}
	got, err = s.PageReadings(ctx, path, 3)
	must(t, err)
	if len(got) != 1 || got[0].Text != "person made three" || got[0].Active {
		t.Fatalf("page 3 readings = %+v, want the retained row, inactive", got)
	}
	// With the person no longer holding the seat, a machine reading takes it.
	must(t, s.AddPageReading(ctx, PageReading{Doc: path, Page: 1, Text: "machine re-read", Source: "machine"}))
	active, err = s.ActiveReadings(ctx, path)
	must(t, err)
	if a := active[1]; a.Text != "machine re-read" || a.Source != "machine" {
		t.Fatalf("active page 1 = %+v, want the machine re-read to take the seat", active)
	}
}

func TestRetainedReadings_ReappliedOnSameHash(t *testing.T) {
	ctx := context.Background()
	s := openMem(t)
	const path = "file:///reingest-same.pdf"
	retainedDoc(t, s, ctx, path)

	reingest(t, s, ctx, path, "hash-v1")

	active, err := s.ActiveReadings(ctx, path)
	must(t, err)
	if a := active[1]; a.Text != "person corrected one" || a.Source != "corrected" || a.By != "carl" {
		t.Fatalf("active page 1 = %+v, want the retained person reading reapplied", active)
	}
	if a := active[3]; a.Text != "person made three" || a.Source != "person" {
		t.Fatalf("active page 3 = %+v, want the retained person reading reapplied", active)
	}
	if _, ok := active[2]; ok {
		t.Fatalf("machine-only page 2 has an active reading: %+v", active[2])
	}

	// Reapply must do work, not merely leave retention untouched: invalidate
	// with a changed hash, then re-ingest the original bytes and expect the
	// readings back in force.
	reingest(t, s, ctx, path, "hash-v2")
	if active, err = s.ActiveReadings(ctx, path); err != nil || len(active) != 1 {
		t.Fatalf("after hash-v2 active = %+v, %v, want only the unstamped page 4", active, err)
	}
	reingest(t, s, ctx, path, "hash-v1")
	active, err = s.ActiveReadings(ctx, path)
	must(t, err)
	if a := active[1]; a.Text != "person corrected one" || !a.Active {
		t.Fatalf("page 1 after reapply = %+v, want retained person reading active", active)
	}
	if a := active[3]; a.Text != "person made three" || !a.Active {
		t.Fatalf("page 3 after reapply = %+v, want retained person reading active", active)
	}
	// The reapplied person reading holds the seat again: a machine re-read
	// lands inactive.
	must(t, s.AddPageReading(ctx, PageReading{Doc: path, Page: 1, Text: "machine re-read", Source: "machine"}))
	active, err = s.ActiveReadings(ctx, path)
	must(t, err)
	if a := active[1]; a.Text != "person corrected one" {
		t.Fatalf("machine re-read unseated the reapplied reading: %+v", active[1])
	}
}

// A machine re-read between removal and SetDocumentHash unseats a retained
// 'person' reading (only 'corrected' holds against a machine), so by the
// time the same-hash reseat runs the machine reading holds the seat. The
// reseat must clear it: exactly one active reading may remain, the retained
// person one.
func TestRetainedReadings_ReseatClearsMachineReadingOnSameHash(t *testing.T) {
	ctx := context.Background()
	s := openMem(t)
	const path = "file:///reingest-machine-between.pdf"
	retainedDoc(t, s, ctx, path)

	// Production order: ingest, then recordPageReadings (a machine
	// AddPageReading), then SetDocumentHash. Ingest alone adds no readings.
	must(t, s.Ingest(ctx, Document{Path: path, Title: "R", Fragments: []Fragment{
		{Page: 1, Text: "new machine page one"}, {Page: 2, Text: "new machine page two"}, {Page: 3, Text: "new machine page three"}}}))
	must(t, s.AddPageReading(ctx, PageReading{Doc: path, Page: 3, Text: "machine re-read three", Source: "machine", Engine: "vision"}))

	// Precondition: the machine reading unseated the retained 'person' one.
	got, err := s.PageReadings(ctx, path, 3)
	must(t, err)
	if len(got) != 2 {
		t.Fatalf("page 3 readings before SetDocumentHash = %+v, want retained + machine", got)
	}
	if got[0].Active || !got[1].Active || got[1].Text != "machine re-read three" {
		t.Fatalf("precondition: page 3 before SetDocumentHash = %+v, want only the machine reading active", got)
	}

	must(t, s.SetDocumentHash(path, "hash-v1"))

	// Exactly one active reading on page 3, and it is the retained person
	// reading. Counting via PageReadings, not ActiveReadings: the map's
	// unordered assignment could hide a second active row.
	got, err = s.PageReadings(ctx, path, 3)
	must(t, err)
	if len(got) != 2 {
		t.Fatalf("page 3 readings after SetDocumentHash = %+v, want retained + machine history", got)
	}
	activeCount := 0
	for _, r := range got {
		if r.Active {
			activeCount++
			if r.Text != "person made three" || r.Source != "person" {
				t.Fatalf("active page 3 reading = %+v, want the retained person reading", r)
			}
		}
	}
	if activeCount != 1 {
		t.Fatalf("page 3 has %d active readings after reseat: %+v, want exactly 1", activeCount, got)
	}
	active, err := s.ActiveReadings(ctx, path)
	must(t, err)
	if a := active[3]; a.Text != "person made three" || a.Source != "person" {
		t.Fatalf("ActiveReadings page 3 = %+v, want the retained person reading", active[3])
	}
}

// The newer-unstamped guard must survive the reseat's seat-clearing: a
// person-made reading recorded after removal (unstamped, newer seq) on the
// same page is not unseated by a same-hash re-ingest.
func TestRetainedReadings_NewUnstampedReadingNotUnseatedBySameHash(t *testing.T) {
	ctx := context.Background()
	s := openMem(t)
	const path = "file:///reingest-newer-unstamped.pdf"
	retainedDoc(t, s, ctx, path)

	// Newer than the retained page-3 reading, made after removal: unstamped.
	must(t, s.AddPageReading(ctx, PageReading{Doc: path, Page: 3, Text: "newer post-removal three", Source: "corrected", By: "carl"}))

	must(t, s.Ingest(ctx, Document{Path: path, Title: "R", Fragments: []Fragment{
		{Page: 1, Text: "new machine page one"}, {Page: 2, Text: "new machine page two"}, {Page: 3, Text: "new machine page three"}}}))
	must(t, s.SetDocumentHash(path, "hash-v1"))

	got, err := s.PageReadings(ctx, path, 3)
	must(t, err)
	activeCount := 0
	for _, r := range got {
		if r.Active {
			activeCount++
			if r.Text != "newer post-removal three" {
				t.Fatalf("active page 3 reading = %+v, want the newer unstamped reading", r)
			}
		}
	}
	if activeCount != 1 {
		t.Fatalf("page 3 has %d active readings after same-hash re-ingest: %+v, want exactly 1", activeCount, got)
	}
}
