package raglit

import (
	"context"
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
