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
