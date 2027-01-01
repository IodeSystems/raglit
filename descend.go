package raglit

import (
	"bytes"
	"context"
	"image"
	_ "image/jpeg"
	_ "image/png"
)

// PageWithDescent transcribes one page, descending into it first when the
// page's pixels flag it low-resolution and the OCR's strategy says descent
// is automatic.
//
// This is the ingest page-read decision point: both ingest call sites
// (unitsToPageText and Store.ocrPageCached) go through it, so a flagged
// oversize page is cut and read instead of being read once at a resolution
// where its text cannot survive. A page that does not descend takes exactly
// the single OCR read it took before descent existed.
func (o *OCR) PageWithDescent(ctx context.Context, img PageImage, dpi int) (string, string, error) {
	if text, descended, err := o.descendPage(ctx, img, dpi); err != nil {
		return "", "", err
	} else if descended {
		return text, "vision", nil
	}
	return o.PageWithEngine(ctx, img)
}

// descendPage runs the RegionReader walk for a flagged page, or reports
// descended=false when the page takes the ordinary single read.
//
// The trigger is pixel arithmetic alone: decode the image, measure it with
// MeasurePage, and let FlagLowResolution decide. No model call happens
// before that decision, and there is no document-kind gate — the page's
// pixels, not a model's account of what the page is, say whether one
// whole-sheet read can be trusted. AutoDescend and a positive Descend on
// the page's selected policy (clauses honored, budgets on the block) are
// the only other conditions, and both come from the strategy block.
func (o *OCR) descendPage(ctx context.Context, img PageImage, dpi int) (text string, descended bool, err error) {
	if o == nil || !o.ReadStrategy.AutoDescend || len(img.Data) == 0 {
		return "", false, nil
	}
	decoded, _, derr := image.Decode(bytes.NewReader(img.Data))
	if derr != nil {
		// Not a decodable raster: the ordinary read decides what it is
		// (and fails, if it must), exactly as before descent.
		return "", false, nil
	}
	wIn, hIn, dpi := pageSizeFromPixels(decoded.Bounds(), dpi)
	measure := MeasurePage(decoded, wIn, hIn, dpi)
	if !measure.LowResolution {
		return "", false, nil
	}
	policy := o.ReadStrategy.StrategyForPage(measure)
	if !policy.AutoDescend || policy.Descend <= 0 {
		return "", false, nil
	}
	rr := &RegionReader{
		Ask:            o.AskWithHint(policy.Hint),
		PageWIn:        wIn,
		PageHIn:        hIn,
		DPI:            dpi,
		MaxDepth:       policy.Descend,
		MaxCalls:       policy.MaxCalls,
		MaxChildren:    policy.MaxChildren,
		MaxTransforms:  policy.MaxTransforms,
		MaxEscalations: policy.MaxEscalations,
		MinRegionIn:    policy.MinRegionIn,
		Hint:           policy.Hint,
		Tile:           policy.Tile,
	}
	root, rerr := rr.Read(ctx, decoded, img.Page)
	text, _ = RegionTranscript(root)
	if rerr != nil && text == "" {
		return "", true, rerr
	}
	if text == "" {
		// The walk read nothing usable; let the single read try instead
		// of landing an empty page.
		return "", false, nil
	}
	// A partial tree still carries the regions that did read — coverage
	// over completeness, as the regions command has always reported it.
	return text, true, nil
}

// pageSizeFromPixels recovers a page's physical size from its raster and
// the dpi it was rendered at: pixels divided by dpi. Without a dpi there
// is no honest physical size, so fall back to a letter page at the base
// render resolution — the same fallback the regions command makes for
// non-PDF images — which never flags and takes the single read.
func pageSizeFromPixels(b image.Rectangle, dpi int) (wIn, hIn float64, effDPI int) {
	if dpi <= 0 {
		return 8.5, 11, baseRenderDPI
	}
	return float64(b.Dx()) / float64(dpi), float64(b.Dy()) / float64(dpi), dpi
}
