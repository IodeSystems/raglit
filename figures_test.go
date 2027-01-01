package raglit

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"testing"
)

// TestSearchFigures_DescriptionEmbeddings ingests a doc whose fragments carry
// [FIGURE: …] markers, then finds the right figure by a query semantically near
// its description — using the text embedder (no image embedder configured).
func TestSearchFigures_DescriptionEmbeddings(t *testing.T) {
	s := openMem(t)
	s.SetEmbedder(NewEmbedder(&fakeVecClient{}, "fake"))
	ctx := context.Background()

	// Two image "pages" so they escalate to the VLM (llm-seg), each transcription
	// carrying a distinct figure marker.
	ocr := NewOCR(&okChatter{text: "body text"})
	// Descriptions use the fake embedder's vocabulary (billing vs auth axes).
	sg := NewSegmenter(&scriptChatter{replies: []string{
		`{"continues_previous":false,"fragments":[{"text":"intro [FIGURE: an invoice billing summary table] outro"}]}`,
		`{"continues_previous":false,"fragments":[{"text":"more [FIGURE: a sequence diagram of the auth token handshake] text"}]}`,
	}})
	units := []ingestUnit{
		{page: 1, mime: "image/png", data: []byte("img1")},
		{page: 2, mime: "image/png", data: []byte("img2")},
	}
	if _, _, err := s.ingestUnits(ctx, sg, ocr, "doc.pdf", "Doc", units, FragConfig{}, nil); err != nil {
		t.Fatal(err)
	}

	// Both figures embedded (text space) → media_vectors has 2 rows.
	if n := countRows(t, s, `SELECT COUNT(*) FROM media_vectors WHERE space='text'`); n != 2 {
		t.Fatalf("media vectors = %d, want 2", n)
	}

	figs, err := s.SearchFigures(ctx, "billing invoice", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(figs) == 0 {
		t.Fatal("no figure hits")
	}
	if want := "an invoice billing summary table"; figs[0].Description != want {
		t.Fatalf("top figure = %q, want %q", figs[0].Description, want)
	}
	if figs[0].Page != 1 || figs[0].FragmentID == 0 {
		t.Fatalf("figure hit missing page/fragment anchor: %+v", figs[0])
	}
}

// stubImageEmbedder returns a fixed vector for any image.
type stubImageEmbedder struct {
	called  int
	aligned bool
}

func (e *stubImageEmbedder) EmbedImage(_ context.Context, _ string, _ []byte) ([]float32, error) {
	e.called++
	return []float32{1, 0, 0}, nil
}
func (e *stubImageEmbedder) Aligned() bool { return e.aligned }

// TestEmbedMedia_ImageEmbedderWins: when an image embedder is configured and the
// crop is on disk, the figure is embedded from the IMAGE, not the description. An
// unaligned embedder tags space "image"; an aligned one "image-aligned".
func TestEmbedMedia_ImageEmbedderWins(t *testing.T) {
	for _, tc := range []struct {
		aligned   bool
		wantSpace string
	}{{false, "image"}, {true, "image-aligned"}} {
		s := openMem(t)
		s.SetEmbedder(NewEmbedder(&fakeVecClient{}, "fake"))
		ie := &stubImageEmbedder{aligned: tc.aligned}
		s.SetImageEmbedder(ie)

		f, err := os.CreateTemp(t.TempDir(), "fig-*.png")
		if err != nil {
			t.Fatal(err)
		}
		f.WriteString("PNGDATA")
		f.Close()

		media := []stagedMedia{{page: 1, kind: "figure", description: "a billing table", imagePath: f.Name()}}
		s.embedMedia(context.Background(), s.textEmbedder(), media)
		if ie.called != 1 {
			t.Fatalf("aligned=%v: image embedder called %d times, want 1", tc.aligned, ie.called)
		}
		if media[0].space != tc.wantSpace || len(media[0].vec) == 0 {
			t.Fatalf("aligned=%v: media space = %q (vec %d), want %q", tc.aligned, media[0].space, len(media[0].vec), tc.wantSpace)
		}
	}
}

func TestParseFigureMarkers(t *testing.T) {
	text := "intro line\n[FIGURE: sequence diagram — client → gateway → auth]\nmore text\n" +
		"[FIGURE: bar chart of latency by region]\ntail"
	got := parseFigureMarkers(text)
	if len(got) != 2 {
		t.Fatalf("want 2 markers, got %d: %v", len(got), got)
	}
	if got[0] != "sequence diagram — client → gateway → auth" {
		t.Fatalf("marker 0 = %q", got[0])
	}
	if parseFigureMarkers("no figures here") != nil {
		t.Fatal("expected nil for text with no markers")
	}
}

func TestExtractMedia_AnchorsToFragmentAndPageImage(t *testing.T) {
	frags := []stagedFrag{
		{page: 1, ord: 0, text: "plain fragment, no figure"},
		{page: 2, ord: 0, text: "before [FIGURE: a pie chart] after"},
	}
	prov := []stagedPage{
		{page: 1, engine: "vision", imgPath: "/pages/p1.png"},
		{page: 2, engine: "vision", imgPath: "/pages/p2.png"},
	}
	media := extractMedia(frags, prov)
	if len(media) != 1 {
		t.Fatalf("want 1 media row, got %d", len(media))
	}
	m := media[0]
	if m.fragIdx != 1 || m.page != 2 || m.description != "a pie chart" {
		t.Fatalf("media = %+v", m)
	}
	if m.imagePath != "/pages/p2.png" { // whole-page fallback for page 2
		t.Fatalf("media image = %q, want the page-2 image", m.imagePath)
	}
	if m.kind != "figure" {
		t.Fatalf("kind = %q", m.kind)
	}
}

// insertFigureVec stores one media row with a vector in the given space.
func insertFigureVec(t *testing.T, s *Store, page int, space string, vec []float32) {
	t.Helper()
	res, err := s.db.Exec(`INSERT INTO media(doc_id,page,ord,kind,description,image_path) VALUES(1,?,?,'figure',?, '')`,
		page, page, "a chart")
	if err != nil {
		t.Fatal(err)
	}
	mid, _ := res.LastInsertId()
	if _, err := s.db.Exec(`INSERT INTO media_vectors(media_id,dim,vec,space) VALUES(?,3,?,?)`, mid, encodeVec(vec), space); err != nil {
		t.Fatal(err)
	}
}

// TestSearchFiguresByImagePath_UnalignedReadsImageSpace: an unaligned image
// tower's query reads only space='image' vectors — the ones text search skips
// as dormant. Text and image-aligned decoys with the same vector must not
// appear, and no text embedder is needed. An aligned tower reads
// 'image-aligned' instead, and no image embedder is an error.
func TestSearchFiguresByImagePath_UnalignedReadsImageSpace(t *testing.T) {
	query := filepath.Join(t.TempDir(), "query.png")
	if err := os.WriteFile(query, []byte("PNGDATA"), 0o644); err != nil {
		t.Fatal(err)
	}
	newStore := func() *Store {
		s := openMem(t)
		if _, err := s.db.Exec(`INSERT INTO documents(path,title,added_at) VALUES('d.pdf','D',1)`); err != nil {
			t.Fatal(err)
		}
		return s
	}
	match := []float32{1, 0, 0} // stubImageEmbedder's vector
	opposite := []float32{-1, 0, 0}

	t.Run("unaligned reads image space only", func(t *testing.T) {
		s := newStore()
		ie := &stubImageEmbedder{aligned: false}
		s.SetImageEmbedder(ie) // no text embedder: the image tower alone serves it
		insertFigureVec(t, s, 1, spaceImage, match)
		insertFigureVec(t, s, 2, spaceImage, opposite)
		insertFigureVec(t, s, 3, spaceText, match)
		insertFigureVec(t, s, 4, spaceImageAligned, match)
		figs, err := s.SearchFiguresByImagePath(context.Background(), query, 10)
		if err != nil {
			t.Fatal(err)
		}
		if ie.called != 1 {
			t.Fatalf("image embedder called %d times, want 1", ie.called)
		}
		if len(figs) != 2 {
			t.Fatalf("want 2 hits (image space only), got %d: %+v", len(figs), figs)
		}
		if figs[0].Page != 1 || figs[0].Score != 1 {
			t.Fatalf("top hit = %+v, want page 1 score 1", figs[0])
		}
		if figs[1].Page != 2 || figs[1].Score != -1 {
			t.Fatalf("second hit = %+v, want page 2 score -1", figs[1])
		}
	})

	t.Run("aligned reads image-aligned only", func(t *testing.T) {
		s := newStore()
		s.SetImageEmbedder(&stubImageEmbedder{aligned: true})
		insertFigureVec(t, s, 1, spaceImage, match)
		insertFigureVec(t, s, 2, spaceImageAligned, match)
		figs, err := s.SearchFiguresByImagePath(context.Background(), query, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(figs) != 1 || figs[0].Page != 2 {
			t.Fatalf("want just the image-aligned figure, got %+v", figs)
		}
	})

	t.Run("no image embedder errors", func(t *testing.T) {
		s := newStore()
		if _, err := s.SearchFiguresByImagePath(context.Background(), query, 10); err == nil {
			t.Fatal("expected error without an image embedder")
		}
	})
}

// TestSearchFiguresByImage_OverlayReadsParentImageSpace: the in-memory image
// query (no file) reads a parent layer's space='image' vectors through the
// branch overlay, with the unaligned space restriction propagated — a
// parent-layer text or image-aligned decoy with the identical vector must
// not appear. Empty data is the absence case: no hit, no embedder call.
func TestSearchFiguresByImage_OverlayReadsParentImageSpace(t *testing.T) {
	parent := openMem(t)
	if _, err := parent.db.Exec(`INSERT INTO documents(path,title,added_at) VALUES('d.pdf','D',1)`); err != nil {
		t.Fatal(err)
	}
	match := []float32{1, 0, 0} // stubImageEmbedder's vector
	insertFigureVec(t, parent, 1, spaceImage, match)
	insertFigureVec(t, parent, 2, spaceText, match)         // decoy: text-query space
	insertFigureVec(t, parent, 3, spaceImageAligned, match) // decoy: aligned space

	child := openMem(t)
	child.parent = parent
	ie := &stubImageEmbedder{aligned: false}
	child.SetImageEmbedder(ie)

	figs, err := child.SearchFiguresByImage(context.Background(), "image/png", []byte("PNGDATA"), 10)
	if err != nil {
		t.Fatal(err)
	}
	if ie.called != 1 {
		t.Fatalf("image embedder called %d times, want 1", ie.called)
	}
	if len(figs) != 1 || figs[0].Page != 1 || figs[0].Score != 1 || figs[0].Path != "d.pdf" {
		t.Fatalf("want only the parent's image-space figure (page 1, score 1), got %+v", figs)
	}

	if figs, err := child.SearchFiguresByImage(context.Background(), "image/png", nil, 10); err != nil || figs != nil {
		t.Fatalf("empty data = %v, %v; want nil, nil", figs, err)
	}
	if ie.called != 1 {
		t.Fatalf("empty data called the embedder: %d calls, want still 1", ie.called)
	}
}

// TestSearchFiguresByImage_InMemoryLocalImageSpace: the in-memory image
// query on a parentless store (no file, no overlay) reads only the space
// the tower writes — space='image' unaligned, 'image-aligned' aligned —
// with text and cross-space decoys excluded. A missing image embedder is
// an error; empty data returns nil without an embedder call. This is the
// local counterpart of the file-based SearchFiguresByImagePath cases.
func TestSearchFiguresByImage_InMemoryLocalImageSpace(t *testing.T) {
	newStore := func() *Store {
		s := openMem(t)
		if _, err := s.db.Exec(`INSERT INTO documents(path,title,added_at) VALUES('d.pdf','D',1)`); err != nil {
			t.Fatal(err)
		}
		return s
	}
	match := []float32{1, 0, 0} // stubImageEmbedder's vector
	opposite := []float32{-1, 0, 0}

	t.Run("unaligned reads image space only", func(t *testing.T) {
		s := newStore()
		ie := &stubImageEmbedder{aligned: false}
		s.SetImageEmbedder(ie) // no text embedder: the image tower alone serves it
		insertFigureVec(t, s, 1, spaceImage, match)
		insertFigureVec(t, s, 2, spaceImage, opposite)
		insertFigureVec(t, s, 3, spaceText, match)         // decoy: text-query space
		insertFigureVec(t, s, 4, spaceImageAligned, match) // decoy: aligned space
		figs, err := s.SearchFiguresByImage(context.Background(), "image/png", []byte("PNGDATA"), 10)
		if err != nil {
			t.Fatal(err)
		}
		if ie.called != 1 {
			t.Fatalf("image embedder called %d times, want 1", ie.called)
		}
		if len(figs) != 2 {
			t.Fatalf("want 2 hits (image space only), got %d: %+v", len(figs), figs)
		}
		if figs[0].Page != 1 || figs[0].Score != 1 || figs[0].Path != "d.pdf" {
			t.Fatalf("top hit = %+v, want page 1 of d.pdf score 1", figs[0])
		}
		if figs[1].Page != 2 || figs[1].Score != -1 {
			t.Fatalf("second hit = %+v, want page 2 score -1", figs[1])
		}
	})

	t.Run("aligned reads image-aligned only", func(t *testing.T) {
		s := newStore()
		s.SetImageEmbedder(&stubImageEmbedder{aligned: true})
		insertFigureVec(t, s, 1, spaceImage, match)        // decoy: unaligned space
		insertFigureVec(t, s, 2, spaceImageAligned, match) // the aligned tower's space
		insertFigureVec(t, s, 3, spaceText, match)         // decoy: text-query space
		figs, err := s.SearchFiguresByImage(context.Background(), "image/png", []byte("PNGDATA"), 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(figs) != 1 || figs[0].Page != 2 || figs[0].Score != 1 {
			t.Fatalf("want just the image-aligned figure (page 2, score 1), got %+v", figs)
		}
	})

	t.Run("no image embedder errors", func(t *testing.T) {
		s := newStore()
		if _, err := s.SearchFiguresByImage(context.Background(), "image/png", []byte("PNGDATA"), 10); err == nil {
			t.Fatal("expected error without an image embedder")
		}
	})

	t.Run("empty data returns nil without an embedder call", func(t *testing.T) {
		s := newStore()
		ie := &stubImageEmbedder{aligned: false}
		s.SetImageEmbedder(ie)
		insertFigureVec(t, s, 1, spaceImage, match)
		if figs, err := s.SearchFiguresByImage(context.Background(), "image/png", nil, 10); err != nil || figs != nil {
			t.Fatalf("empty data = %v, %v; want nil, nil", figs, err)
		}
		if ie.called != 0 {
			t.Fatalf("empty data called the embedder %d times, want 0", ie.called)
		}
	})
}

// TestSearchFiguresByImage_GrandparentOverlayRecursion: a three-layer
// chain (grandparent -> parent -> leaf) reads space='image' vectors two
// parent levels up, reusing the query vector embedded once by the leaf.
// Text and image-aligned decoys with the stub's vector are excluded at
// every level, and the grandparent, middle-layer and leaf hits merge and
// re-rank by score — not by layer.
func TestSearchFiguresByImage_GrandparentOverlayRecursion(t *testing.T) {
	newLayer := func(path string) *Store {
		s := openMem(t)
		if _, err := s.db.Exec(`INSERT INTO documents(path,title,added_at) VALUES(?,?,1)`, path, path); err != nil {
			t.Fatal(err)
		}
		return s
	}
	match := []float32{1, 0, 0} // stubImageEmbedder's vector

	grandparent := newLayer("grandparent.pdf")
	insertFigureVec(t, grandparent, 1, spaceImage, match)        // score 1: top, two levels up
	insertFigureVec(t, grandparent, 2, spaceText, match)         // decoy: text-query space
	insertFigureVec(t, grandparent, 3, spaceImageAligned, match) // decoy: aligned space

	parent := newLayer("parent.pdf")
	insertFigureVec(t, parent, 1, spaceImage, []float32{0.6, 0.8, 0}) // score 0.6
	insertFigureVec(t, parent, 2, spaceText, match)                   // decoy: text-query space
	insertFigureVec(t, parent, 3, spaceImageAligned, match)           // decoy: aligned space
	parent.parent = grandparent

	leaf := newLayer("leaf.pdf")
	insertFigureVec(t, leaf, 1, spaceImage, []float32{0, 1, 0}) // score 0
	insertFigureVec(t, leaf, 2, spaceText, match)               // decoy: text-query space
	insertFigureVec(t, leaf, 3, spaceImageAligned, match)       // decoy: aligned space
	leaf.parent = parent
	ie := &stubImageEmbedder{aligned: false}
	leaf.SetImageEmbedder(ie) // only the leaf has an embedder: parents must reuse qv

	figs, err := leaf.SearchFiguresByImage(context.Background(), "image/png", []byte("PNGDATA"), 10)
	if err != nil {
		t.Fatal(err)
	}
	if ie.called != 1 {
		t.Fatalf("image embedder called %d times, want 1 (leaf only)", ie.called)
	}
	if len(figs) != 3 {
		t.Fatalf("want 3 hits (one image-space figure per layer, no decoys), got %d: %+v", len(figs), figs)
	}
	if figs[0].Path != "grandparent.pdf" || figs[0].Page != 1 || figs[0].Score != 1 {
		t.Fatalf("top hit = %+v, want grandparent.pdf page 1 score 1", figs[0])
	}
	if figs[1].Path != "parent.pdf" || figs[1].Page != 1 || math.Abs(figs[1].Score-0.6) > 1e-6 {
		t.Fatalf("second hit = %+v, want parent.pdf page 1 score 0.6", figs[1])
	}
	if figs[2].Path != "leaf.pdf" || figs[2].Page != 1 || figs[2].Score != 0 {
		t.Fatalf("third hit = %+v, want leaf.pdf page 1 score 0", figs[2])
	}

	if figs, err := leaf.SearchFiguresByImage(context.Background(), "image/png", nil, 10); err != nil || figs != nil {
		t.Fatalf("empty data = %v, %v; want nil, nil", figs, err)
	}
	if ie.called != 1 {
		t.Fatalf("empty data called the embedder: %d calls, want still 1", ie.called)
	}
}

// TestSearchFiguresFusedPath_CombinesBothTowers: with an unaligned image
// tower, the text ranking (b.pdf top, a.pdf second) and the image ranking
// (a.pdf top, c.pdf second) are disjoint figure sets. Fusion must put a.pdf
// first — it is the only document both towers find — with a score that is the
// SUM of its two RRF terms, beating either tower's top hit alone.
func TestSearchFiguresFusedPath_CombinesBothTowers(t *testing.T) {
	s := openMem(t)
	tv := &fakeVecClient{}
	s.SetEmbedder(NewEmbedder(tv, "fake"))
	ie := &stubImageEmbedder{aligned: false} // returns [1,0,0]
	s.SetImageEmbedder(ie)
	ctx := context.Background()
	for _, p := range []string{"a.pdf", "b.pdf", "c.pdf"} {
		if _, err := s.db.Exec(`INSERT INTO documents(path,title,added_at) VALUES(?,?,1)`, p, p); err != nil {
			t.Fatal(err)
		}
	}
	insert := func(docID int64, page int, space string, vec []float32) {
		res, err := s.db.Exec(`INSERT INTO media(doc_id,page,ord,kind,description,image_path) VALUES(?,?,?,'figure','a chart','')`, docID, page, page)
		if err != nil {
			t.Fatal(err)
		}
		mid, _ := res.LastInsertId()
		if _, err := s.db.Exec(`INSERT INTO media_vectors(media_id,dim,vec,space) VALUES(?,3,?,?)`, mid, encodeVec(vec), space); err != nil {
			t.Fatal(err)
		}
	}
	// Text query "billing invoice" embeds to [0,0,1] (fakeVecClient).
	insert(2, 1, spaceText, []float32{0, 0, 1})  // b: text rank 0 (score 1)
	insert(1, 1, spaceText, []float32{1, 0, 0})  // a: text rank 1 (score 0)
	insert(1, 2, spaceImage, []float32{1, 0, 0}) // a: image rank 0 (stub vector)
	insert(3, 1, spaceImage, []float32{0, 1, 0}) // c: image rank 1 (score 0)

	// Controls: neither tower alone puts a.pdf first on both signals.
	if figs, err := s.SearchFigures(ctx, "billing invoice", 10); err != nil || len(figs) != 2 || figs[0].Path != "b.pdf" {
		t.Fatalf("text-only control = %+v (err %v), want b.pdf first", figs, err)
	}
	if figs, err := s.SearchFiguresByImage(ctx, "image/png", []byte("PNGDATA"), 10); err != nil || len(figs) != 2 || figs[0].Path != "a.pdf" {
		t.Fatalf("image-only control = %+v (err %v), want a.pdf first", figs, err)
	}
	textCalls, imageCalls := tv.calls, ie.called

	figs, err := s.SearchFiguresFusedPath(ctx, "billing invoice", "image/png", []byte("PNGDATA"), "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(figs) != 4 {
		t.Fatalf("fused = %+v, want all 4 figures", figs)
	}
	if figs[0].Path != "a.pdf" {
		t.Fatalf("fused top = %+v, want a.pdf (the only document both towers find)", figs[0])
	}
	want := 1.0/60.0 + 1.0/61.0 // image rank 0 + text rank 1
	if math.Abs(figs[0].Score-want) > 1e-9 {
		t.Fatalf("fused top score = %v, want %v (sum of both towers' RRF terms)", figs[0].Score, want)
	}
	if figs[0].Score <= 1.0/60.0 {
		t.Fatalf("fused top score %v does not exceed a single tower's top term 1/60", figs[0].Score)
	}
	if figs[1].Path != "b.pdf" {
		t.Fatalf("fused second = %+v, want b.pdf", figs[1])
	}
	if tv.calls != textCalls+1 || ie.called != imageCalls+1 {
		t.Fatalf("fused called text %d (was %d) and image %d (was %d), want one each", tv.calls, textCalls, ie.called, imageCalls)
	}
	// pathPrefix constrains BOTH towers, not just one: only a.pdf figures
	// survive, with the lead figure still carrying the summed document score.
	figs, err = s.SearchFiguresFusedPath(ctx, "billing invoice", "image/png", []byte("PNGDATA"), "a", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(figs) != 2 {
		t.Fatalf("prefixed fused = %+v, want the 2 a.pdf figures only", figs)
	}
	for _, f := range figs {
		if f.Path != "a.pdf" {
			t.Fatalf("prefixed fused = %+v, want only a.pdf", figs)
		}
	}
	// Within the filtered pool a.pdf is rank 0 on both towers, so the lead
	// figure carries 1/60+1/60 and the other keeps its single-list 1/60.
	if math.Abs(figs[0].Score-2.0/60.0) > 1e-9 || math.Abs(figs[1].Score-1.0/60.0) > 1e-9 {
		t.Fatalf("prefixed fused scores = %v, %v; want %v, %v", figs[0].Score, figs[1].Score, 2.0/60.0, 1.0/60.0)
	}
	if tv.calls != textCalls+2 || ie.called != imageCalls+2 {
		t.Fatalf("prefixed fused called text %d and image %d, want two each total", tv.calls, ie.called)
	}
	// Absence: an empty input fuses nothing and embeds nothing.
	if figs, err := s.SearchFiguresFusedPath(ctx, "billing invoice", "image/png", nil, "", 10); err != nil || figs != nil {
		t.Fatalf("empty image = %v, %v; want nil, nil", figs, err)
	}
	if figs, err := s.SearchFiguresFusedPath(ctx, "", "image/png", []byte("PNGDATA"), "", 10); err != nil || figs != nil {
		t.Fatalf("empty query = %v, %v; want nil, nil", figs, err)
	}
	if tv.calls != textCalls+2 || ie.called != imageCalls+2 {
		t.Fatalf("empty inputs called an embedder: text %d, image %d", tv.calls, ie.called)
	}
}

// TestSearchFigures_AlignedDefaultUnchanged: with the shipped aligned
// embedder, the fused entry point must be the plain text path — same hits,
// same order, same cosine scores, the dormant space='image' figure still
// absent, and the image embedder never called.
func TestSearchFigures_AlignedDefaultUnchanged(t *testing.T) {
	s := openMem(t)
	tv := &fakeVecClient{}
	s.SetEmbedder(NewEmbedder(tv, "fake"))
	ie := &stubImageEmbedder{aligned: true}
	s.SetImageEmbedder(ie)
	ctx := context.Background()
	if _, err := s.db.Exec(`INSERT INTO documents(path,title,added_at) VALUES('d.pdf','D',1)`); err != nil {
		t.Fatal(err)
	}
	billing := []float32{0, 0, 1} // fakeVecClient's vector for "billing invoice"
	insertFigureVec(t, s, 1, spaceImageAligned, billing)
	insertFigureVec(t, s, 2, spaceImage, billing) // dormant under an aligned tower
	insertFigureVec(t, s, 3, spaceText, billing)

	baseline, err := s.SearchFigures(ctx, "billing invoice", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(baseline) != 2 {
		t.Fatalf("baseline = %+v, want 2 hits (aligned + text; space='image' absent)", baseline)
	}
	calls := tv.calls

	figs, err := s.SearchFiguresFusedPath(ctx, "billing invoice", "image/png", []byte("PNGDATA"), "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if ie.called != 0 {
		t.Fatalf("aligned fused path called the image embedder %d times, want 0", ie.called)
	}
	if len(figs) != len(baseline) {
		t.Fatalf("fused = %+v, want baseline %+v", figs, baseline)
	}
	for i := range baseline {
		if figs[i] != baseline[i] {
			t.Fatalf("fused hit %d = %+v, want identical to baseline %+v", i, figs[i], baseline[i])
		}
	}
	if tv.calls != calls+1 {
		t.Fatalf("fused called the text embedder %d times (was %d), want exactly one", tv.calls, calls)
	}
	// No image supplied: still the plain text path, not an empty fusion.
	figs, err = s.SearchFiguresFusedPath(ctx, "billing invoice", "image/png", nil, "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if ie.called != 0 {
		t.Fatalf("aligned fused path without image called the image embedder %d times, want 0", ie.called)
	}
	if len(figs) != len(baseline) {
		t.Fatalf("fused without image = %+v, want baseline %+v", figs, baseline)
	}
	for i := range baseline {
		if figs[i] != baseline[i] {
			t.Fatalf("fused-without-image hit %d = %+v, want identical to baseline %+v", i, figs[i], baseline[i])
		}
	}
	if tv.calls != calls+2 {
		t.Fatalf("fused without image called the text embedder %d times (was %d), want two total", tv.calls, calls)
	}
}

// TestFuseFigureRRF_PerFigureAndPerDocument exercises the fusion directly:
// the path-level test ranks disjoint figure sets (one vector per figure),
// so it cannot reach a figure ranked by both towers. Here a1 is top in
// both lists, a2 is a second figure for the same document, and the lead
// figure must carry the document's summed best-rank score while a2 keeps
// only its own single-list score.
func TestFuseFigureRRF_PerFigureAndPerDocument(t *testing.T) {
	text := []FigureHit{
		{Path: "a.pdf", MediaID: 1},
		{Path: "a.pdf", MediaID: 2},
		{Path: "b.pdf", MediaID: 3},
	}
	image := []FigureHit{
		{Path: "a.pdf", MediaID: 1},
		{Path: "c.pdf", MediaID: 4},
	}
	got := fuseFigureRRF(text, image, 10)
	if len(got) != 4 {
		t.Fatalf("fused = %+v, want 4 hits", got)
	}
	wantOrder := []struct {
		path string
		id   int64
	}{{"a.pdf", 1}, {"a.pdf", 2}, {"c.pdf", 4}, {"b.pdf", 3}}
	wantScore := []float64{2.0 / 60.0, 1.0 / 61.0, 1.0 / 61.0, 1.0 / 62.0}
	for i, w := range wantOrder {
		if got[i].Path != w.path || got[i].MediaID != w.id || math.Abs(got[i].Score-wantScore[i]) > 1e-9 {
			t.Fatalf("fused[%d] = %+v, want %s/%d score %v (full: %+v)", i, got[i], w.path, w.id, wantScore[i], got)
		}
	}
	if got := fuseFigureRRF(nil, nil, 10); got != nil {
		t.Fatalf("fuseFigureRRF(nil, nil) = %+v, want nil", got)
	}
}
