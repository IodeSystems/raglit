package raglit

import (
	"bytes"
	"context"
	"fmt"
	"image/png"
	"strings"
	"testing"

	"github.com/iodesystems/agentkit/llm"
)

// descendChatter answers region reads by call order: the first call is the
// root, later calls are the sub-regions the walk descended into. Each
// sub-region gets a distinct transcription so a transcript that lists them
// proves they — not one whole-page reading — landed in the page text.
type descendChatter struct {
	calls   int
	propose bool
}

func (c *descendChatter) ChatStream(_ context.Context, _ []llm.Message, _ []llm.ToolDef,
	_ *llm.ChatOpts) (<-chan llm.StreamChunk, error) {
	c.calls++
	if c.calls == 1 {
		if c.propose {
			return streamReply(`{"transcription_markdown":"ROOT OVERVIEW","description":"ROOT OVERVIEW","kind":"text-block","regions":[{"x":0,"y":0,"w":0.5,"h":0.5,"kind":"text-block"},{"x":0.5,"y":0.5,"w":0.5,"h":0.5,"kind":"text-block"}]}`), nil
		}
		return streamReply(`{"transcription_markdown":"ROOT OVERVIEW","description":"ROOT OVERVIEW","kind":"text-block"}`), nil
	}
	return streamReply(fmt.Sprintf(
		`{"transcription_markdown":"TILE FRAGMENT %d","description":"TILE FRAGMENT %d"}`, c.calls, c.calls)), nil
}

func pngOf(t *testing.T, w, h int) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, speckledPage(w, h)); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// flaggedPage is a 27 x 36.7 inch sheet rendered at 50 dpi: its pixels
// measure ~3 tokens per square inch, far below the letter baseline, so
// MeasurePage flags it low-resolution.
const flaggedDPI = 50

func flaggedPage(t *testing.T) PageImage {
	t.Helper()
	return PageImage{Page: 1, Mime: "image/png", Data: pngOf(t, 1350, 1835)}
}

// letterPage is the same pixels at letter size: 1700 x 2200 at 200 dpi
// measures at the baseline and is not flagged.
func letterPage(t *testing.T) PageImage {
	t.Helper()
	return PageImage{Page: 1, Mime: "image/png", Data: pngOf(t, 1700, 2200)}
}

func descendOCR(c *descendChatter, st StrategyConfig) *OCR {
	o := NewOCR(c)
	o.ReadStrategy = st
	return o
}

func TestDescendAutoDescendsFlaggedPage(t *testing.T) {
	t.Parallel()
	c := &descendChatter{propose: true}
	o := descendOCR(c, StrategyConfig{AutoDescend: true, Descend: 2})
	text, engine, err := o.PageWithDescent(context.Background(), flaggedPage(t), flaggedDPI)
	if err != nil {
		t.Fatal(err)
	}
	if engine != "vision" {
		t.Errorf("engine = %q, want vision", engine)
	}
	if c.calls < 3 {
		t.Fatalf("a flagged page with AutoDescend must descend, not take one whole-page read: %d call(s)", c.calls)
	}
	if !strings.Contains(text, "ROOT OVERVIEW") {
		t.Errorf("transcript lost the root reading: %q", text)
	}
	if !strings.Contains(text, "TILE FRAGMENT") {
		t.Errorf("transcript lost the descended sub-region readings: %q", text)
	}
	// The same page, AutoDescend off: exactly the one whole-page read.
	c2 := &descendChatter{propose: true}
	text2, _, err := descendOCR(c2, StrategyConfig{Descend: 2}).PageWithDescent(context.Background(), flaggedPage(t), flaggedDPI)
	if err != nil {
		t.Fatal(err)
	}
	if c2.calls != 1 {
		t.Errorf("without AutoDescend the page must take a single read, got %d calls", c2.calls)
	}
	if !strings.Contains(text2, "ROOT OVERVIEW") {
		t.Errorf("single read text = %q", text2)
	}
}

func TestDescendTileFragmentsLandInPageText(t *testing.T) {
	t.Parallel()
	c := &descendChatter{}
	o := descendOCR(c, StrategyConfig{AutoDescend: true, Descend: 2, Tile: true})
	pages, err := unitsToPageText(context.Background(),
		[]ingestUnit{{page: 1, mime: "image/png", data: flaggedPage(t).Data, dpi: 50}}, o)
	if err != nil {
		t.Fatal(err)
	}
	if len(pages) != 1 {
		t.Fatalf("want 1 page, got %d", len(pages))
	}
	if c.calls < 4 {
		t.Fatalf("tiling must produce sub-region reads, got %d call(s)", c.calls)
	}
	// Every tile fragment the walk read must be in the indexed page text,
	// and the page must not be a single whole-page reading.
	fragments := 0
	for i := 2; i <= c.calls; i++ {
		if strings.Contains(pages[0].Text, fmt.Sprintf("TILE FRAGMENT %d", i)) {
			fragments++
		}
	}
	if fragments < 3 {
		t.Errorf("want at least 3 tile fragments in the page text, got %d (calls=%d): %q",
			fragments, c.calls, pages[0].Text)
	}
	if !strings.Contains(pages[0].Text, "ROOT OVERVIEW") {
		t.Errorf("page text lost the root reading: %q", pages[0].Text)
	}
}

func TestDescendTriggerIsPixelTestOnly(t *testing.T) {
	t.Parallel()
	// Same strategy, same model behaviour; only the pixels differ. The
	// letter page takes one read, the oversize sheet descends — and the
	// descent fires even though the root reading calls itself a
	// text-block, not a drawing: no document-kind gate stands in front
	// of the pixel test.
	strategy := StrategyConfig{AutoDescend: true, Descend: 2, Tile: true}
	cLetter := &descendChatter{}
	text, _, err := descendOCR(cLetter, strategy).PageWithDescent(context.Background(), letterPage(t), 200)
	if err != nil {
		t.Fatal(err)
	}
	if cLetter.calls != 1 {
		t.Errorf("an unflagged letter page must take a single read, got %d calls", cLetter.calls)
	}
	if !strings.Contains(text, "ROOT OVERVIEW") {
		t.Errorf("letter page text = %q", text)
	}
	cFlagged := &descendChatter{}
	if _, _, err := descendOCR(cFlagged, strategy).PageWithDescent(context.Background(), flaggedPage(t), flaggedDPI); err != nil {
		t.Fatal(err)
	}
	if cFlagged.calls < 4 {
		t.Errorf("a flagged page must descend on its pixels alone, got %d calls", cFlagged.calls)
	}
	// Unknown dpi: the letter fallback never flags, so no descent.
	cUnknown := &descendChatter{}
	if _, _, err := descendOCR(cUnknown, strategy).PageWithDescent(context.Background(), flaggedPage(t), 0); err != nil {
		t.Fatal(err)
	}
	if cUnknown.calls != 1 {
		t.Errorf("a page with no dpi must fall back to the single read, got %d calls", cUnknown.calls)
	}
}

// The pipeline ingest path (Store.ocrPageCached) must descend a flagged
// page even when the cache already holds a whole-page reading for it:
// descent is decided before the cache is consulted, so a cached single
// read cannot silently undo it. A cache-first ordering would return the
// seeded reading with cached=true and no model calls at all.
func TestDescendOcrPageCachedDescendsOverCache(t *testing.T) {
	t.Parallel()
	s := testStore(t)
	img := flaggedPage(t)
	s.putPageOCR(pageImageSHA(img.Data), "vision", "SEEDED WHOLE-PAGE READING", 1)
	if seeded, _, ok := s.cachedPageOCR(pageImageSHA(img.Data)); !ok || seeded != "SEEDED WHOLE-PAGE READING" {
		t.Fatalf("seed did not land in the cache: ok=%v text=%q", ok, seeded)
	}

	c := &descendChatter{}
	o := descendOCR(c, StrategyConfig{AutoDescend: true, Descend: 2, Tile: true})
	text, engine, cached, err := s.ocrPageCached(context.Background(), o, img, flaggedDPI)
	if err != nil {
		t.Fatal(err)
	}
	if cached {
		t.Errorf("flagged page returned the cached whole-page reading; descent must run before the cache")
	}
	if engine != "vision" {
		t.Errorf("engine = %q, want vision", engine)
	}
	if c.calls < 4 {
		t.Fatalf("flagged page over a seeded cache must descend and tile, got %d call(s)", c.calls)
	}
	if strings.Contains(text, "SEEDED WHOLE-PAGE READING") {
		t.Errorf("page text is the seeded whole-page reading, not a descent: %q", text)
	}
	fragments := 0
	for i := 2; i <= c.calls; i++ {
		if strings.Contains(text, fmt.Sprintf("TILE FRAGMENT %d", i)) {
			fragments++
		}
	}
	if fragments < 3 {
		t.Errorf("want at least 3 tile fragments in the page text, got %d (calls=%d): %q",
			fragments, c.calls, text)
	}
	if !strings.Contains(text, "ROOT OVERVIEW") {
		t.Errorf("page text lost the root reading: %q", text)
	}
}
