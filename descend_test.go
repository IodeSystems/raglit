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

func descendOCR(c Chatter, st StrategyConfig) *OCR {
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

// The loop, not just the function: ingestUnits must carry a flagged page's
// dpi and the OCR strategy through to ocrPageCached, so a seeded whole-page
// reading in the page cache cannot short-circuit descent at the loop either.
// A cache-first regression — or a loop that drops dpi/strategy before the
// call — would pass TestDescendOcrPageCachedDescendsOverCache and still
// index the seeded single read here. A nil segmenter takes the deterministic
// overlap fragmenter, so no segmenter chatter is needed.
func TestDescendIngestUnitsDescendsOverSeededCache(t *testing.T) {
	t.Parallel()
	s := testStore(t)
	img := flaggedPage(t)
	s.putPageOCR(pageImageSHA(img.Data), "vision", "SEEDED WHOLE-PAGE READING", 1)
	if seeded, _, ok := s.cachedPageOCR(pageImageSHA(img.Data)); !ok || seeded != "SEEDED WHOLE-PAGE READING" {
		t.Fatalf("seed did not land in the cache: ok=%v text=%q", ok, seeded)
	}

	c := &descendChatter{}
	docPath := "flagged.pdf"
	n, _, err := s.ingestUnits(context.Background(), nil,
		descendOCR(c, StrategyConfig{AutoDescend: true, Descend: 2, Tile: true}),
		docPath, "Flagged",
		[]ingestUnit{{page: 1, mime: "image/png", data: img.Data, dpi: flaggedDPI}},
		FragConfig{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		t.Fatal("ingest committed no fragments")
	}
	if c.calls < 4 {
		t.Fatalf("flagged page through ingestUnits over a seeded cache must descend and tile, got %d call(s)", c.calls)
	}

	// What landed in the index, read back from the committed fragments (the
	// identity fragment is generated downstream and is not ingest's text).
	rows, err := s.db.Query(`SELECT f.text FROM fragments f JOIN documents d ON d.id = f.doc_id
		WHERE d.path = ? AND f.origin <> 'identity' ORDER BY f.page, f.ord`, docPath)
	if err != nil {
		t.Fatal(err)
	}
	var indexed strings.Builder
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		indexed.WriteString(text)
		indexed.WriteString("\n")
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	got := indexed.String()
	if !strings.Contains(got, "ROOT OVERVIEW") {
		t.Errorf("indexed text lost the root reading: %q", got)
	}
	fragments := 0
	for i := 2; i <= c.calls; i++ {
		if strings.Contains(got, fmt.Sprintf("TILE FRAGMENT %d", i)) {
			fragments++
		}
	}
	if fragments < 3 {
		t.Errorf("want at least 3 tile fragments in the indexed text, got %d (calls=%d): %q",
			fragments, c.calls, got)
	}
	if strings.Contains(got, "SEEDED WHOLE-PAGE READING") {
		t.Errorf("indexed text is the seeded whole-page reading, not a descent: %q", got)
	}

	// The FTS index must answer for the fragments too, not only the row scan.
	hits, err := s.Search("TILE FRAGMENT", 10)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, h := range hits {
		if h.Path == docPath && strings.Contains(h.Text, "TILE FRAGMENT") {
			found = true
		}
	}
	if !found {
		t.Errorf("Search did not return a tile fragment from %s: %+v", docPath, hits)
	}
	if seededHits, err := s.Search("SEEDED", 10); err != nil {
		t.Fatal(err)
	} else if len(seededHits) != 0 {
		t.Errorf("Search returned the seeded whole-page reading: %+v", seededHits)
	}
}

// An unflagged page must be indistinguishable from the read that predates
// descent: same single model call, same engine, byte-for-byte the same text
// PageWithEngine returns. Any descent machinery that fires, transforms, or
// re-wraps the reply on this path fails the equality, not just a call count.
func TestDescendUnflaggedPageTakesSingleRead(t *testing.T) {
	t.Parallel()
	strategy := StrategyConfig{
		AutoDescend: true, Descend: 2, Tile: true, Hint: "monument calls",
		MaxCalls: 40, MaxChildren: 8, MaxTransforms: 2, MaxEscalations: 4,
	}
	c := &descendChatter{propose: true}
	text, engine, err := descendOCR(c, strategy).PageWithDescent(context.Background(), letterPage(t), 200)
	if err != nil {
		t.Fatal(err)
	}
	if engine != "vision" {
		t.Errorf("engine = %q, want vision", engine)
	}
	if c.calls != 1 {
		t.Fatalf("an unflagged page must take exactly one read, got %d calls", c.calls)
	}
	if !strings.Contains(text, "ROOT OVERVIEW") {
		t.Errorf("single read text = %q", text)
	}
	if strings.Contains(text, "TILE FRAGMENT") {
		t.Errorf("unflagged page produced descent fragments: %q", text)
	}

	// The control: the pre-descent entry point on a fresh fake.
	c2 := &descendChatter{propose: true}
	want, wantEngine, err := descendOCR(c2, strategy).PageWithEngine(context.Background(), letterPage(t))
	if err != nil {
		t.Fatal(err)
	}
	if c2.calls != 1 {
		t.Fatalf("control PageWithEngine made %d calls, want 1", c2.calls)
	}
	if text != want || engine != wantEngine {
		t.Errorf("unflagged PageWithDescent is not the single read: got (%q, %q), PageWithEngine gave (%q, %q)",
			text, engine, want, wantEngine)
	}
}

// descendProbe records every prompt it is handed and answers by call role:
// the first non-escalation call is the root, later ones are children, and a
// prompt forbidding transcription is a turn-3 escalation. It lets a budget
// test state exactly what the walk asked for and count what it spent.
type descendProbe struct {
	calls      int
	prompts    []string
	root       string
	child      func(call int) string
	escalation string
}

func (p *descendProbe) ChatStream(_ context.Context, msgs []llm.Message, _ []llm.ToolDef,
	_ *llm.ChatOpts) (<-chan llm.StreamChunk, error) {
	p.calls++
	var b strings.Builder
	for _, m := range msgs {
		b.WriteString(m.Content)
		for _, part := range m.Parts {
			if part.Type == "" || part.Type == "text" {
				b.WriteString(part.Text)
			}
		}
	}
	p.prompts = append(p.prompts, b.String())
	if strings.Contains(b.String(), "DO NOT TRANSCRIBE") && p.escalation != "" {
		return streamReply(p.escalation), nil
	}
	if p.calls == 1 {
		return streamReply(p.root), nil
	}
	if p.child != nil {
		return streamReply(p.child(p.calls)), nil
	}
	return streamReply(`{"transcription_markdown":"FRAGMENT","description":"FRAGMENT","kind":"text-block"}`), nil
}

func rootWithProposals(regions string) string {
	return fmt.Sprintf(`{"transcription_markdown":"ROOT OVERVIEW","description":"ROOT OVERVIEW","kind":"text-block","regions":[%s]}`, regions)
}

// gridProposals names n distinct side-by-side blocks, each 2.2 x 11 inches
// on the flagged 27 x 36.7in sheet — comfortably above the default
// MinRegionIn, and non-overlapping so the duplicate-proposal filter keeps all.
func gridProposals(n int) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = fmt.Sprintf(`{"x":%.2f,"y":0.1,"w":0.08,"h":0.3,"kind":"text-block"}`, float64(i)*0.1)
	}
	return strings.Join(parts, ",")
}

func fragmentReply(call int) string {
	return fmt.Sprintf(`{"transcription_markdown":"FRAGMENT %d","description":"FRAGMENT %d","kind":"text-block"}`, call, call)
}

func countEscalationPrompts(p *descendProbe) int {
	n := 0
	for _, prompt := range p.prompts {
		if strings.Contains(prompt, "DO NOT TRANSCRIBE") {
			n++
		}
	}
	return n
}

// Every budget from the strategy block must bound the walk through the
// ingest entry point, zero budgets must fall back to RegionReader defaults,
// and Hint must reach the reader — including a clause's Hint over the
// block's. Each subtest drives PageWithDescent on a flagged page whose root
// asks for more work than the budget allows.
func TestDescendBudgetsAndHintBoundDescent(t *testing.T) {
	t.Parallel()

	t.Run("MaxCalls stops descent at the budget", func(t *testing.T) {
		p := &descendProbe{root: rootWithProposals(gridProposals(8)), child: fragmentReply}
		o := descendOCR(p, StrategyConfig{
			AutoDescend: true, Descend: 5, MaxCalls: 3, MaxChildren: 8,
		})
		text, _, err := o.PageWithDescent(context.Background(), flaggedPage(t), flaggedDPI)
		if err != nil {
			t.Fatal(err)
		}
		if p.calls != 3 {
			t.Errorf("MaxCalls=3 must stop the walk at 3 calls, got %d", p.calls)
		}
		if !strings.Contains(text, "ROOT OVERVIEW") || !strings.Contains(text, "FRAGMENT 2") {
			t.Errorf("budget-truncated transcript lost a read that was spent: %q", text)
		}
	})

	t.Run("MaxCalls also bounds the tiled path", func(t *testing.T) {
		// Tiling bypasses MaxChildren (a partition is not a proposal list),
		// so MaxCalls is the only budget standing between a tile grid and
		// the model: it must still stop the walk.
		p := &descendProbe{root: rootWithProposals(""), child: fragmentReply}
		o := descendOCR(p, StrategyConfig{
			AutoDescend: true, Descend: 2, Tile: true, MaxCalls: 3, MaxChildren: 8,
		})
		if _, _, err := o.PageWithDescent(context.Background(), flaggedPage(t), flaggedDPI); err != nil {
			t.Fatal(err)
		}
		if p.calls != 3 {
			t.Errorf("tiled descent with MaxCalls=3 made %d calls, want 3", p.calls)
		}
	})

	t.Run("MaxChildren caps children per node", func(t *testing.T) {
		p := &descendProbe{root: rootWithProposals(gridProposals(10)), child: fragmentReply}
		o := descendOCR(p, StrategyConfig{
			AutoDescend: true, Descend: 5, MaxCalls: 40, MaxChildren: 2,
		})
		if _, _, err := o.PageWithDescent(context.Background(), flaggedPage(t), flaggedDPI); err != nil {
			t.Fatal(err)
		}
		if p.calls != 3 {
			t.Errorf("MaxChildren=2 must allow root + 2 children, got %d calls", p.calls)
		}
	})

	t.Run("MinRegionIn filters proposals below it", func(t *testing.T) {
		// A 30-inch floor swallows every 2.2 x 11in proposal: root only.
		p := &descendProbe{root: rootWithProposals(gridProposals(8)), child: fragmentReply}
		o := descendOCR(p, StrategyConfig{
			AutoDescend: true, Descend: 2, MaxCalls: 40, MaxChildren: 8, MinRegionIn: 30,
		})
		text, _, err := o.PageWithDescent(context.Background(), flaggedPage(t), flaggedDPI)
		if err != nil {
			t.Fatal(err)
		}
		if p.calls != 1 {
			t.Errorf("MinRegionIn=30 must filter every proposal, got %d calls", p.calls)
		}
		if strings.Contains(text, "FRAGMENT") {
			t.Errorf("filtered proposals still landed in the transcript: %q", text)
		}
		// Zero falls back to the 1-inch default, which these proposals clear.
		p2 := &descendProbe{root: rootWithProposals(gridProposals(8)), child: fragmentReply}
		o2 := descendOCR(p2, StrategyConfig{
			AutoDescend: true, Descend: 2, MaxCalls: 40, MaxChildren: 8,
		})
		if _, _, err := o2.PageWithDescent(context.Background(), flaggedPage(t), flaggedDPI); err != nil {
			t.Fatal(err)
		}
		if p2.calls != 9 {
			t.Errorf("zero MinRegionIn must use the 1in default and descend, got %d calls", p2.calls)
		}
	})

	t.Run("MaxTransforms caps refinements", func(t *testing.T) {
		transforms := `{"x":0,"y":0,"w":1,"h":1,"rotation":90,"kind":"text-block"},` +
			`{"x":0,"y":0,"w":1,"h":1,"rotation":180,"kind":"text-block"}`
		child := func(call int) string {
			switch call {
			case 2:
				return fmt.Sprintf(`{"transcription_markdown":"CHILD SHORT","description":"CHILD SHORT","kind":"text-block","regions":[%s]}`, transforms)
			case 3:
				return `{"transcription_markdown":"ALT NINETY A LONGER READING WITH DISTINCT WORDS BEYOND THE CHILD","description":"ALT NINETY","kind":"text-block","regions":[` + transforms + `]}`
			default:
				return `{"transcription_markdown":"ALT ONE EIGHTY AN EVEN LONGER READING WITH STILL MORE DISTINCT WORDS BEYOND THE NINETY DEGREE READ","description":"ALT ONE EIGHTY","kind":"text-block","regions":[` + transforms + `]}`
			}
		}
		for _, tc := range []struct {
			maxTransforms int
			wantCalls     int
			wantText      string
			notText       string
		}{
			{1, 3, "ALT NINETY", "ALT ONE EIGHTY"},
			{2, 4, "ALT ONE EIGHTY", ""},
			{0, 4, "ALT ONE EIGHTY", ""}, // zero → RegionReader default of 2
		} {
			p := &descendProbe{
				root:  rootWithProposals(`{"x":0.3,"y":0.3,"w":0.2,"h":0.2,"kind":"text-block"}`),
				child: child,
			}
			o := descendOCR(p, StrategyConfig{
				AutoDescend: true, Descend: 2, MaxCalls: 40, MaxChildren: 8,
				MaxTransforms: tc.maxTransforms,
			})
			text, _, err := o.PageWithDescent(context.Background(), flaggedPage(t), flaggedDPI)
			if err != nil {
				t.Fatalf("MaxTransforms=%d: %v", tc.maxTransforms, err)
			}
			if p.calls != tc.wantCalls {
				t.Errorf("MaxTransforms=%d: got %d calls, want %d", tc.maxTransforms, p.calls, tc.wantCalls)
			}
			if !strings.Contains(text, tc.wantText) {
				t.Errorf("MaxTransforms=%d: transcript lost %q: %q", tc.maxTransforms, tc.wantText, text)
			}
			if tc.notText != "" && strings.Contains(text, tc.notText) {
				t.Errorf("MaxTransforms=%d: transcript contains %q past the budget: %q", tc.maxTransforms, tc.notText, text)
			}
		}
	})

	t.Run("MaxEscalations caps turn-3 calls", func(t *testing.T) {
		for _, tc := range []struct {
			maxEscalations  int
			wantEscalations int
		}{
			{2, 2},
			{0, 4}, // zero → RegionReader default of 4
		} {
			p := &descendProbe{
				root: rootWithProposals(gridProposals(8)),
				child: func(int) string {
					return `{"transcription_markdown":"CHILD FRAGMENT","description":"cannot read this","kind":"text-block","verdict":"escalate","because":"shows something else"}`
				},
				escalation: `{"action":"keep","because":"child stands","description":"parent keeps child"}`,
			}
			o := descendOCR(p, StrategyConfig{
				AutoDescend: true, Descend: 2, MaxCalls: 60, MaxChildren: 8,
				MaxEscalations: tc.maxEscalations,
			})
			if _, _, err := o.PageWithDescent(context.Background(), flaggedPage(t), flaggedDPI); err != nil {
				t.Fatalf("MaxEscalations=%d: %v", tc.maxEscalations, err)
			}
			if got := countEscalationPrompts(p); got != tc.wantEscalations {
				t.Errorf("MaxEscalations=%d: %d turn-3 calls, want %d", tc.maxEscalations, got, tc.wantEscalations)
			}
			if want := 1 + 8 + tc.wantEscalations; p.calls != want {
				t.Errorf("MaxEscalations=%d: %d total calls, want %d (root + 8 children + escalations)", tc.maxEscalations, p.calls, want)
			}
		}
	})

	t.Run("zero budgets use RegionReader defaults", func(t *testing.T) {
		// Ten proposals against the default MaxChildren of 8: an unbounded
		// mapping would read all ten, a zero-as-none mapping would read none.
		p := &descendProbe{root: rootWithProposals(gridProposals(10)), child: fragmentReply}
		o := descendOCR(p, StrategyConfig{AutoDescend: true, Descend: 2})
		if _, _, err := o.PageWithDescent(context.Background(), flaggedPage(t), flaggedDPI); err != nil {
			t.Fatal(err)
		}
		if p.calls != 9 {
			t.Errorf("zero budgets must fall back to defaults (8 children), got %d calls", p.calls)
		}
	})

	t.Run("Hint reaches every prompt and a clause hint wins", func(t *testing.T) {
		// A page large enough to need two canvases (19M px > the 16,384-token
		// cap at any dpi), so the root is not FitsWhole and is asked with
		// PromptRoot — the small flaggedPage fixture fits one canvas and its
		// root is deliberately asked plain, with no hint block.
		img := PageImage{Page: 1, Mime: "image/png", Data: pngOf(t, 4400, 4400)}
		p := &descendProbe{root: rootWithProposals(gridProposals(2)), child: fragmentReply}
		o := descendOCR(p, StrategyConfig{
			AutoDescend: true, Descend: 2, Hint: "BLOCK HINT SENTINEL",
			MaxCalls: 40, MaxChildren: 8,
			When: []StrategyWhenClause{
				{LowResolution: true, Policy: StrategyPolicy{
					Descend: 2, Hint: "CLAUSE HINT SENTINEL",
				}},
			},
		})
		if _, _, err := o.PageWithDescent(context.Background(), img, 130); err != nil {
			t.Fatal(err)
		}
		if p.calls != 3 {
			t.Fatalf("want root + 2 children, got %d calls", p.calls)
		}
		for i, prompt := range p.prompts {
			if !strings.Contains(prompt, "CLAUSE HINT SENTINEL") {
				t.Errorf("prompt %d lost the clause hint:\n%s", i, prompt)
			}
			if strings.Contains(prompt, "BLOCK HINT SENTINEL") {
				t.Errorf("prompt %d carried the block hint over the clause hint", i)
			}
		}
		// No hint configured: no prompt gains the caller-hint block.
		p2 := &descendProbe{root: rootWithProposals(gridProposals(2)), child: fragmentReply}
		if _, _, err := descendOCR(p2, StrategyConfig{
			AutoDescend: true, Descend: 2, MaxCalls: 40, MaxChildren: 8,
		}).PageWithDescent(context.Background(), img, 130); err != nil {
			t.Fatal(err)
		}
		for i, prompt := range p2.prompts {
			if strings.Contains(prompt, "WHAT THE CALLER IS LOOKING FOR") {
				t.Errorf("prompt %d gained a hint block with no Hint configured", i)
			}
		}
	})
}
