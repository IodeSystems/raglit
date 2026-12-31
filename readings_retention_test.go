package raglit

import (
	"context"
	"testing"
)

// Person-made page readings survive removal; machine readings do not.
// Both Withdraw and the watcher's removal go through DeleteDocument, so
// this is the one place the split has to hold. Retained readings carry
// the document's content_hash at removal time for the re-ingest path.
func TestDeleteDocument_RetainsPersonMadeReadingsDropsMachine(t *testing.T) {
	ctx := context.Background()
	s := openMem(t)
	const path = "file:///retained.pdf"
	const keep = "file:///keep.pdf"

	must(t, s.Ingest(ctx, Document{Path: path, Title: "R", Fragments: []Fragment{
		{Page: 1, Text: "machine page one"}, {Page: 2, Text: "machine page two"}}}))
	must(t, s.SetDocumentHash(path, "hash-v1"))
	must(t, s.Ingest(ctx, Document{Path: keep, Title: "K", Fragments: []Fragment{{Page: 1, Text: "keep me"}}}))

	add := func(r PageReading) { must(t, s.AddPageReading(ctx, r)) }
	add(PageReading{Doc: path, Page: 1, Text: "machine read", Source: "machine", Engine: "vision"})
	add(PageReading{Doc: path, Page: 1, Text: "person corrected one", Source: "corrected", By: "carl", Note: "read at 200%"})
	add(PageReading{Doc: path, Page: 2, Text: "machine only", Source: "machine"})
	// A person-made source that is neither 'corrected' nor 'machine': the
	// spec defines person-made as source != 'machine', so retention must
	// not be narrowed to 'corrected'. Page 3 pairs it with a machine
	// reading on the same page.
	add(PageReading{Doc: path, Page: 3, Text: "machine read three", Source: "machine"})
	add(PageReading{Doc: path, Page: 3, Text: "person made three", Source: "person", By: "carl"})
	add(PageReading{Doc: keep, Page: 1, Text: "keep machine", Source: "machine"})

	must(t, s.DeleteDocument(path))

	// The document itself is gone.
	var n int
	must(t, s.db.QueryRow(`SELECT COUNT(*) FROM documents WHERE path = ?`, path).Scan(&n))
	if n != 0 {
		t.Fatalf("document still present after DeleteDocument: %d row(s)", n)
	}

	// Page 1: only the person-made reading survives, intact.
	got, err := s.PageReadings(ctx, path, 1)
	must(t, err)
	if len(got) != 1 {
		t.Fatalf("page 1 readings = %+v, want only the person-made one", got)
	}
	if got[0].Text != "person corrected one" || got[0].Source != "corrected" || !got[0].Active || got[0].By != "carl" || got[0].Note != "read at 200%" {
		t.Fatalf("retained reading changed: %+v", got[0])
	}
	// Page 2: machine-only, so nothing survives.
	got, err = s.PageReadings(ctx, path, 2)
	must(t, err)
	if len(got) != 0 {
		t.Fatalf("page 2 readings = %+v, want none (machine readings are dropped)", got)
	}
	// Page 3: the non-'corrected' person-made reading survives while the
	// machine reading on the same page is dropped.
	got, err = s.PageReadings(ctx, path, 3)
	must(t, err)
	if len(got) != 1 || got[0].Text != "person made three" || got[0].Source != "person" || got[0].By != "carl" {
		t.Fatalf("page 3 readings = %+v, want only the 'person' reading", got)
	}
	// The retained row is stamped with the hash at removal time.
	var stamped string
	must(t, s.db.QueryRow(`SELECT content_hash FROM page_readings WHERE doc = ? AND page = 1`, path).Scan(&stamped))
	if stamped != "hash-v1" {
		t.Fatalf("retained content_hash = %q, want %q", stamped, "hash-v1")
	}
	must(t, s.db.QueryRow(`SELECT content_hash FROM page_readings WHERE doc = ? AND page = 3`, path).Scan(&stamped))
	if stamped != "hash-v1" {
		t.Fatalf("page 3 retained content_hash = %q, want %q", stamped, "hash-v1")
	}

	// Second delete: the document row is already gone, so there is no hash
	// to stamp from. The retained readings and their first-removal stamps
	// must be left exactly as the first delete left them.
	must(t, s.DeleteDocument(path))
	got, err = s.PageReadings(ctx, path, 1)
	must(t, err)
	if len(got) != 1 || got[0].Text != "person corrected one" {
		t.Fatalf("second delete changed page 1 readings: %+v", got)
	}
	must(t, s.db.QueryRow(`SELECT content_hash FROM page_readings WHERE doc = ? AND page = 1`, path).Scan(&stamped))
	if stamped != "hash-v1" {
		t.Fatalf("second delete changed page 1 stamp: %q, want %q", stamped, "hash-v1")
	}
	got, err = s.PageReadings(ctx, path, 3)
	must(t, err)
	if len(got) != 1 || got[0].Text != "person made three" || got[0].Source != "person" {
		t.Fatalf("second delete changed page 3 readings: %+v", got)
	}
	must(t, s.db.QueryRow(`SELECT content_hash FROM page_readings WHERE doc = ? AND page = 3`, path).Scan(&stamped))
	if stamped != "hash-v1" {
		t.Fatalf("second delete changed page 3 stamp: %q, want %q", stamped, "hash-v1")
	}
	if got, _ = s.PageReadings(ctx, path, 2); len(got) != 0 {
		t.Fatalf("second delete resurrected page 2 readings: %+v", got)
	}
	// An untouched document keeps even its machine readings.
	got, err = s.PageReadings(ctx, keep, 1)
	must(t, err)
	if len(got) != 1 || got[0].Text != "keep machine" {
		t.Fatalf("untouched document's readings = %+v, want the machine reading", got)
	}

	// Machine-only document: removal leaves no readings at all.
	const onlyMachine = "file:///only-machine.pdf"
	must(t, s.Ingest(ctx, Document{Path: onlyMachine, Fragments: []Fragment{{Page: 1, Text: "x"}}}))
	add(PageReading{Doc: onlyMachine, Page: 1, Text: "machine", Source: "machine"})
	must(t, s.DeleteDocument(onlyMachine))
	if got, _ := s.PageReadings(ctx, onlyMachine, 1); len(got) != 0 {
		t.Fatalf("machine-only document retained %+v, want none", got)
	}

	// Person-only document via RemoveDocument (the watcher path): all retained.
	const onlyPerson = "file:///only-person.pdf"
	must(t, s.Ingest(ctx, Document{Path: onlyPerson, Fragments: []Fragment{{Page: 1, Text: "y"}}}))
	must(t, s.SetDocumentHash(onlyPerson, "hash-person"))
	add(PageReading{Doc: onlyPerson, Page: 1, Text: "person", Source: "corrected", By: "carl"})
	must(t, s.RemoveDocument(onlyPerson, false))
	got, err = s.PageReadings(ctx, onlyPerson, 1)
	must(t, err)
	if len(got) != 1 || got[0].Text != "person" {
		t.Fatalf("RemoveDocument dropped a person-made reading: %+v", got)
	}

	// No readings: removal is still a no-op success.
	const bare = "file:///bare.pdf"
	must(t, s.Ingest(ctx, Document{Path: bare, Fragments: []Fragment{{Text: "z"}}}))
	must(t, s.DeleteDocument(bare))
}
