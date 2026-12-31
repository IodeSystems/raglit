package main

import (
	"context"
	"encoding/json"
	"fmt"
	"image"
	_ "image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/iodesystems/agentkit/llm"
	"github.com/iodesystems/raglit"
	flag "github.com/spf13/pflag"
)

// runRegions reads one page as a tree of regions.
//
// Separate from `ocr` because it answers a different question. `ocr` asks "what
// does this page say"; this asks "what is here, and where do I need to look
// closer" — which is the only workable question for a sheet whose text is
// physically too small to survive one look.
func runRegions(args []string) error {
	fs := flag.NewFlagSet("regions", flag.ExitOnError)
	lf := addLLMFlags(fs)
	homeOf, _ := addHomeFlags(fs)
	page := fs.Int("page", 1, "page number")
	dpi := fs.Int("dpi", 0,
		"render resolution; 0 derives it from the sheet's area, its native scan and the "+
			"encoder's token budget (see ChooseDPI)")
	depth := fs.Int("depth", 0, "descend this many levels into the sheet (0 = read the whole sheet and stop)")
	calls := fs.Int("max-calls", 40, "model calls allowed for the whole page")
	hint := fs.String("hint", "", "what you are looking for; threaded into every prompt (e.g. \"every bearing, distance and monument call on the drawing\")")
	tile := fs.Bool("tile", true, "subdivide a large low-resolution drawing geometrically instead of asking it where to look")
	asJSON := fs.Bool("json", false, "emit the region tree as JSON")
	write := fs.Bool("write", false, "record the read in <doc>.raglit-regions.json beside the document")
	backfill := fs.Bool("backfill-damage", false, "measure the pixels of ALREADY-RECORDED regions and flag blurred/faded; no model calls")
	apply := fs.Bool("apply", false, "with --backfill-damage, write the flags back (default is to report only)")
	quiet := fs.Bool("quiet", false, "with --backfill-damage, only the summary")
	traceDir := fs.String("trace", "",
		"write a machine-readable record to DIR/log.jsonl: one JSON object per model call, "+
			"tagged with the document, page, region id, depth and tokens/in² it was reading")
	verbose := fs.Bool("verbose", false,
		"report every TURN on stderr: what was read, what it proposed, what was routed to a descent "+
			"or a transform, what tiled, what escalated and what the parent answered")
	fs.Parse(args)

	// Backfill measures reads that already happened. It takes no model, needs no
	// vision endpoint, and accepts many documents or a directory — so it returns
	// before every check below, all of which are about producing a NEW read.
	if *backfill {
		docs, derr := collectRegionDocs(fs.Args())
		if derr != nil {
			return derr
		}
		return runBackfillDamage(docs, *apply, *quiet)
	}
	if fs.NArg() < 1 || fs.NArg() > 2 {
		return fmt.Errorf("usage: raglit regions [flags] FILE [REGION-ID]\n" +
			"  with a REGION-ID, re-read that recorded region and graft the result back")
	}
	path := fs.Arg(0)
	var only string
	if fs.NArg() == 2 {
		only = fs.Arg(1)
	}
	lf.resolve(homeOf())
	if err := lf.requireVision(); err != nil {
		return err
	}

	wIn, hIn, err := pageSizeInches(path, *page)
	if err != nil {
		return err
	}
	// DERIVE THE RESOLUTION unless told otherwise. `regions` took --dpi literally
	// and never consulted ChooseDPI, which is why the root of an oversized sheet
	// read at 4 tokens/in² against a readable baseline of 39: at 200 DPI a 991
	// sq in survey is 38,740 image tokens, the server crushes it to fit 16,384,
	// and every halving costs detail. Rendering it LOWER reads better — 130 DPI
	// is 16,351 tokens, fits whole, and delivers 16.5 t/in².
	nativeDPI := raglit.NativeDPI(context.Background(), path, *page)
	if *dpi <= 0 {
		d := raglit.ChooseDPI(0, wIn*hIn, nativeDPI,
			raglit.DefaultMaxImageTokens, raglit.RenderPolicy{})
		*dpi = d.DPI
		if *verbose {
			fmt.Fprintf(os.Stderr, "  regions | render %s\n", d.String())
		}
	}
	// The gate: descent only pays when the source holds more resolution than
	// one canvas can show. When it does not, refuse to descend and say so —
	// the read proceeds whole at the DPI the decision picked.
	if *depth > 0 && !raglit.ShouldDescend(nativeDPI, wIn*hIn) {
		cap := raglit.DPICapForArea(wIn*hIn, raglit.DefaultMaxImageTokens)
		fmt.Fprintf(os.Stderr, "  gate: descent refused (native %d dpi ≤ cap %d at %.1f sq in) — reading whole\n",
			nativeDPI, cap, wIn*hIn)
		*depth = 0
	}
	img, err := renderPage(path, *page, *dpi)
	if err != nil {
		return err
	}
	b := img.Bounds()
	fmt.Fprintf(os.Stderr, "page %d: %.1f x %.1f in (%.0f sq in), rendered %dx%d at %d dpi\n",
		*page, wIn, hIn, wIn*hIn, b.Dx(), b.Dy(), *dpi)

	ocr := raglit.NewOCR(lf.visionClient())
	ocr.Model = *lf.visionModel
	// Per-kind routing (F11): when config names a transcription or
	// describer model, build one client per such model on the vision
	// endpoint, so AskWithHint can route each descended zone by its
	// proposed kind. Unset, the OCR keeps its single vision client and
	// routing is a no-op.
	if cfg, _, cerr := raglit.LoadConfig(homeOf()); cerr == nil && cfg.PerKindModelsConfigured() {
		ocr.KindConfig = cfg
		ocr.KindClients = make(map[string]raglit.Chatter)
		if cfg.TranscriptionModel != "" {
			ocr.KindClients[cfg.TranscriptionModel] = lf.visionClientForModel(cfg.TranscriptionModel)
		}
		if cfg.DescribeModel != "" {
			ocr.KindClients[cfg.DescribeModel] = lf.visionClientForModel(cfg.DescribeModel)
		}
	}
	if *verbose {
		ocr.Trace = os.Stderr
	}
	// Independent of --verbose, and of --json: the tree on stdout says where the
	// walk ARRIVED, this says what every call did on the way. A descent without
	// it is the one arm of a comparison nobody can explain.
	if *traceDir != "" {
		tf, terr := openTraceLog(*traceDir)
		if terr != nil {
			return terr
		}
		defer tf.Close()
		ocr.TraceJSONL = tf
	}
	rr := &raglit.RegionReader{
		Ask: ocr.AskWithHint(*hint), PageWIn: wIn, PageHIn: hIn, DPI: *dpi,
		MaxDepth: *depth, MaxCalls: *calls, Hint: *hint, Tile: *tile,
		Doc: filepath.Base(path),
	}
	if *verbose {
		rr.Trace = os.Stderr
	}
	// With a REGION-ID, re-enter at that recorded region rather than at the whole
	// page.
	//
	// This is what a tree that spent itself on the margins needs: raising --depth
	// re-runs the sheet and re-derives the same split, so without this there was
	// no way to say "go into THAT one harder". The recorded bbox, rotation and
	// dpi are what make it possible — the crop is reproducible byte for byte,
	// which is the same property `raglit region` relies on.
	if only != "" {
		root, rerr := rr.ReadInto(context.Background(), img, *page, path, only)
		if rerr != nil {
			return rerr
		}
		return emitRegions(root, path, *page, wIn, hIn, *dpi, b.Dx(), b.Dy(), *write, *asJSON)
	}

	root, rerr := rr.Read(context.Background(), img, *page)
	// A partial tree is still worth printing — and worth RECORDING: the whole
	// design is that a failed descent costs detail rather than coverage, and a
	// region that was read before the failure has text somebody may have to
	// attest.
	if *write {
		text, spans := raglit.RegionTranscript(root)
		out, werr := raglit.WriteRegionDoc(path, raglit.RegionPage{
			Page: *page, WidthIn: wIn, HeightIn: hIn, DPI: *dpi,
			PxW: b.Dx(), PxH: b.Dy(), Root: root, Text: text, Spans: spans,
		})
		if werr != nil {
			return werr
		}
		fmt.Fprintf(os.Stderr, "recorded %d region(s) → %s\n", len(root.Flatten()), out)
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(root); err != nil {
			return err
		}
	} else {
		fmt.Print(root)
		fmt.Fprintf(os.Stderr, "\n%d region(s), %d leaf/leaves\n", len(root.Flatten()), len(root.Leaves()))
	}
	return rerr
}

// visionClientForModel builds a client for a per-kind model on the same
// vision endpoint (and batch retry policy) as visionClient: per-kind
// models differ from the vision model by id only.
func (f *llmFlags) visionClientForModel(model string) *llm.Client {
	c := llm.NewClient(f.or(f.vision).url, f.or(f.vision).key, model)
	c.Retry5xxAttempts = visionRetry5xxAttempts
	return c
}

// pageSizeInches reads a page's PHYSICAL size, which is the input that decides
// everything here: the encoder's budget is per image, so square inches are what
// resolution is spent on.
func pageSizeInches(path string, page int) (float64, float64, error) {
	if !strings.EqualFold(filepath.Ext(path), ".pdf") {
		// An image file has no physical size; assume letter so the arithmetic
		// stays meaningful rather than dividing by a guess of zero.
		return 8.5, 11, nil
	}
	out, err := exec.Command("pdfinfo", "-f", strconv.Itoa(page), "-l", strconv.Itoa(page), path).Output()
	if err != nil {
		return 0, 0, fmt.Errorf("pdfinfo: %w", err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		if !strings.Contains(line, "size:") {
			continue
		}
		f := strings.Fields(line)
		for i, tok := range f {
			if tok == "x" && i > 0 {
				w, e1 := strconv.ParseFloat(f[i-1], 64)
				h, e2 := strconv.ParseFloat(f[i+1], 64)
				if e1 == nil && e2 == nil {
					return w / 72, h / 72, nil // points to inches
				}
			}
		}
	}
	return 0, 0, fmt.Errorf("could not read page size from pdfinfo")
}

func renderPage(path string, page, dpi int) (image.Image, error) {
	if !strings.EqualFold(filepath.Ext(path), ".pdf") {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		im, _, derr := image.Decode(f)
		return im, derr
	}
	dir, err := os.MkdirTemp("", "raglit-regions-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	prefix := filepath.Join(dir, "p")
	ps := strconv.Itoa(page)
	cmd := exec.Command("pdftoppm", "-png", "-r", strconv.Itoa(dpi),
		"-f", ps, "-l", ps, "-singlefile", path, prefix)
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("pdftoppm: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	f, err := os.Open(prefix + ".png")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	im, _, derr := image.Decode(f)
	return im, derr
}

// emitRegions writes and/or prints a tree, shared by the whole-page read and the
// re-read of one region so the two cannot drift in what they record.
func emitRegions(root *raglit.Region, path string, page int, wIn, hIn float64, dpi, pxW, pxH int, write, asJSON bool) error {
	if write {
		text, spans := raglit.RegionTranscript(root)
		out, err := raglit.WriteRegionDoc(path, raglit.RegionPage{
			Page: page, WidthIn: wIn, HeightIn: hIn, DPI: dpi,
			PxW: pxW, PxH: pxH, Root: root, Text: text, Spans: spans,
		})
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "recorded %d region(s) → %s\n", len(root.Flatten()), out)
	}
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(root)
	}
	fmt.Print(root)
	fmt.Fprintf(os.Stderr, "\n%d region(s), %d leaf/leaves\n", len(root.Flatten()), len(root.Leaves()))
	return nil
}
