package raglit

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// One rule on every read path: a document whose source file is gone is out,
// decided by a live stat before any page is cut, so a present document
// behind it still fills the page — and it is back when the file returns.

func ingestFromFile(t *testing.T, s *Store, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	must(t, s.Ingest(context.Background(), Document{Path: path, Title: path,
		Fragments: []Fragment{{Page: 1, Text: text}}}))
	// The stamp the ingest pipeline puts on a document read from a file.
	must(t, s.SetDocumentHash(path, "h"))
}

func goneTestHitPaths(hits []Hit) []string {
	out := make([]string, 0, len(hits))
	for _, h := range hits {
		out = append(out, h.Path)
	}
	return out
}

func TestGoneSourceDocumentsOmittedBeforePaginationOnEveryReadPath(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	t.Run("text search fills the page past gone hits", func(t *testing.T) {
		s := openMem(t)
		// Three gone documents, each ranked ahead of every present one by
		// term repetition (present fragments are padded, so their single
		// "zebra" scores lower). Three matters: the public Search
		// over-fetches fetch=2*limit from searchLocal, so with only one
		// gone hit ahead a SQL-LIMIT-then-dropGone searchLocal still
		// fills the page; three gone hits ahead of a fetch of 4 leave
		// only one present hit. The direct searchLocal call below
		// discriminates regardless of that over-fetch factor.
		var gonePaths []string
		for i := range 3 {
			gone := filepath.Join(dir, "text", "gone-"+string(rune('0'+i))+".md")
			ingestFromFile(t, s, gone, strings.Repeat("zebra ", 12)+"canary")
			must(t, os.Remove(gone))
			gonePaths = append(gonePaths, gone)
		}
		for _, p := range []string{"present-a.md", "present-b.md", "present-c.md"} {
			must(t, s.Ingest(ctx, Document{Path: p, Fragments: []Fragment{{Page: 1, Text: "zebra " + strings.Repeat("padding ", 30) + "canary"}}}))
		}
		// Directly, at the page size: a LIMIT applied before dropGone
		// returns only gone hits here and drops to empty.
		hits, err := s.searchLocal("zebra", SearchFilter{}, 2)
		must(t, err)
		if len(hits) != 2 {
			t.Fatalf("searchLocal = %v, want 2 present hits", goneTestHitPaths(hits))
		}
		for _, h := range hits {
			for _, gone := range gonePaths {
				if h.Path == gone {
					t.Fatalf("gone document in searchLocal results: %v", goneTestHitPaths(hits))
				}
			}
		}
		hits, err = s.Search("zebra", 2)
		must(t, err)
		if len(hits) != 2 {
			t.Fatalf("search = %v, want 2 present hits", goneTestHitPaths(hits))
		}
		for _, h := range hits {
			for _, gone := range gonePaths {
				if h.Path == gone {
					t.Fatalf("gone document in search results: %v", goneTestHitPaths(hits))
				}
			}
		}
		// Restoring the source brings it back: the omission is a live
		// stat, not a deletion.
		must(t, os.WriteFile(gonePaths[0], []byte("x"), 0o644))
		hits, err = s.Search("zebra", 10)
		must(t, err)
		found := false
		for _, h := range hits {
			if h.Path == gonePaths[0] {
				found = true
			}
		}
		if !found {
			t.Fatalf("restored document missing from search: %v", goneTestHitPaths(hits))
		}
	})

	t.Run("vector search omits gone documents", func(t *testing.T) {
		s := openMem(t)
		s.SetEmbedder(NewEmbedder(&fakeVecClient{}, "fake"))
		gone := filepath.Join(dir, "vec", "gone.md")
		ingestFromFile(t, s, gone, "access token refresh flow")
		must(t, os.Remove(gone))
		for _, p := range []string{"vec-a.md", "vec-b.md"} {
			must(t, s.Ingest(ctx, Document{Path: p, Fragments: []Fragment{{Page: 1, Text: "access token refresh flow"}}}))
		}
		hits, err := s.VecSearch(ctx, "token refresh", 2)
		must(t, err)
		if len(hits) != 2 {
			t.Fatalf("vec search = %v, want 2 present hits", goneTestHitPaths(hits))
		}
		for _, h := range hits {
			if h.Path == gone {
				t.Fatalf("gone document in vector results: %v", goneTestHitPaths(hits))
			}
		}
	})

	t.Run("figures omit gone documents", func(t *testing.T) {
		s := openMem(t)
		s.SetEmbedder(NewEmbedder(&fakeVecClient{}, "fake"))
		gone := filepath.Join(dir, "fig", "gone.pdf")
		// fromFile is content_hash <> '' (fromFileSQL); present docs carry none.
		if _, err := s.db.Exec(`INSERT INTO documents(path,title,added_at,content_hash) VALUES(?, '', 1, 'h')`, gone); err != nil {
			t.Fatal(err)
		}
		var goneID int64
		if err := s.db.QueryRow(`SELECT id FROM documents WHERE path = ?`, gone).Scan(&goneID); err != nil {
			t.Fatal(err)
		}
		var presentIDs []int64
		for _, p := range []string{"/fig/present-a.pdf", "/fig/present-b.pdf"} {
			res, err := s.db.Exec(`INSERT INTO documents(path,title,added_at) VALUES(?, '', 1)`, p)
			must(t, err)
			id, _ := res.LastInsertId()
			presentIDs = append(presentIDs, id)
		}
		billing := encodeVec([]float32{0, 0, 1})
		for _, id := range append([]int64{goneID}, presentIDs...) {
			res, err := s.db.Exec(`INSERT INTO media(doc_id,page,ord,kind,description,image_path) VALUES(?,1,0,'figure','a billing chart','')`, id)
			must(t, err)
			mid, _ := res.LastInsertId()
			if _, err := s.db.Exec(`INSERT INTO media_vectors(media_id,dim,vec,space) VALUES(?,3,?,'text')`, mid, billing); err != nil {
				t.Fatal(err)
			}
		}
		figs, err := s.SearchFigures(ctx, "billing", 2)
		must(t, err)
		if len(figs) != 2 {
			t.Fatalf("figures = %d, want 2 present: %+v", len(figs), figs)
		}
		for _, f := range figs {
			if f.Path == gone {
				t.Fatalf("gone document in figure results: %+v", figs)
			}
		}
	})

	t.Run("similar omits gone documents", func(t *testing.T) {
		s := openMem(t)
		ingest(t, s, "probe.pdf", deedText)
		ingest(t, s, "present-filing.pdf", filler("schedule", 20), deedText)
		gone := filepath.Join(dir, "sim", "gone-filing.pdf")
		ingestFromFile(t, s, gone, deedText)
		// ingestFromFile ingests one fragment; give the gone doc the same
		// filing shape by re-ingesting it with filler around the deed.
		must(t, s.Ingest(ctx, Document{Path: gone, Fragments: []Fragment{
			{Page: 1, Text: filler("schedule", 20)},
			{Page: 2, Text: deedText},
		}}))
		must(t, s.SetDocumentHash(gone, "h"))
		if _, errs := s.SketchAll(FoldWidth, SampleMod); len(errs) > 0 {
			t.Fatalf("SketchAll errs %v", errs)
		}
		must(t, os.Remove(gone))
		rep, err := s.SimilarIndexed("probe.pdf", SimilarOpts{})
		must(t, err)
		if len(rep.Matches) != 1 || rep.Matches[0].Path != "present-filing.pdf" {
			t.Fatalf("similar = %+v, want only present-filing.pdf", rep.Matches)
		}
	})

	t.Run("document list omits gone documents", func(t *testing.T) {
		s := openMem(t)
		gone := filepath.Join(dir, "list", "gone.md")
		ingestFromFile(t, s, gone, "gone list canary")
		must(t, s.Ingest(ctx, Document{Path: "present.md", Fragments: []Fragment{{Page: 1, Text: "present list canary"}}}))
		must(t, os.Remove(gone))
		docs, err := s.Documents()
		must(t, err)
		if len(docs) != 1 || docs[0].Path != "present.md" {
			t.Fatalf("Documents() = %+v, want only present.md", docs)
		}
	})
}
