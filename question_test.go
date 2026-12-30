package raglit

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

// TestQuestionFragmentRoundTripsWithRefs inserts a question fragment with
// refs (one with a quoted span, one without) and reads it back through
// search: the refs must survive in Hit.Refs, stay out of the searchable
// text, and keep the fragment out of the document's own words.
func TestQuestionFragmentRoundTripsWithRefs(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	ctx := context.Background()
	if err := s.Ingest(ctx, Document{
		Path: "/corpus/q.pdf", Title: "q.pdf",
		Fragments: []Fragment{{Page: 1, Ord: 0, Text: "The deed conveys the parcel to the buyer."}},
	}); err != nil {
		t.Fatal(err)
	}
	var docID int64
	if err := s.db.QueryRow(`SELECT id FROM documents WHERE path=?`, "/corpus/q.pdf").Scan(&docID); err != nil {
		t.Fatal(err)
	}
	want := []QuestionRef{
		// QuokkaSpanWord appears ONLY in this quote, in no fragment text.
		{Page: 1, Ord: 0, Quote: "conveys the parcel to the buyer QuokkaSpanWord"},
		{Page: 2, Ord: 1}, // no quoted span: page/ord alone
	}
	refs, err := marshalQuestionRefs(want)
	if err != nil {
		t.Fatal(err)
	}
	// The quote-only word must never become searchable.
	_, err = s.db.Exec(
		`INSERT INTO fragments (doc_id, page, ord, text, origin, refs) VALUES (?, 0, 0, ?, ?, ?)`,
		docID, "What parcel does the QuokkaUniqueTerm deed convey?", fragOriginQuestion, refs)
	if err != nil {
		t.Fatal(err)
	}

	hits, err := s.Search("QuokkaUniqueTerm", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 {
		t.Fatalf("hits = %d, want 1 (the question fragment)", len(hits))
	}
	if hits[0].Origin != fragOriginQuestion {
		t.Errorf("origin = %q, want %q", hits[0].Origin, fragOriginQuestion)
	}
	if !reflect.DeepEqual(hits[0].Refs, want) {
		t.Errorf("Refs = %+v, want %+v", hits[0].Refs, want)
	}

	// The quoted span lives only in refs: searching a word that appears
	// solely in the quote (not in any fragment text) finds nothing.
	if hits, err := s.Search("QuokkaSpanWord", 10); err != nil {
		t.Fatal(err)
	} else if len(hits) != 0 {
		t.Errorf("searching a quote-only word returned %d hits, want 0 — refs are not searchable text", len(hits))
	}

	// The plain fragment round-trips with no Refs, and the question is
	// not part of the document's own words.
	own, err := s.Search("parcel", 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range own {
		if h.Origin == "" && h.Refs != nil {
			t.Errorf("own-words hit carries Refs %+v, want nil", h.Refs)
		}
	}
	c, err := s.DocText("/corpus/q.pdf", 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range c.Pages {
		if strings.Contains(p.Text, "QuokkaUniqueTerm") {
			t.Errorf("DocText picked up the question fragment: %q", p.Text)
		}
	}
	docs, err := s.Documents()
	if err != nil {
		t.Fatal(err)
	}
	if docs[0].Fragments != 1 {
		t.Errorf("fragment count = %d, want 1 — the question is not one of the document's fragments", docs[0].Fragments)
	}
}
