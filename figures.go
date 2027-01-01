package raglit

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
)

// Figures explained into fragments.
//
// A scanned/diagram page needs a VLM to become text at all; while the model is
// there, the OCR prompt (figurePrompt) also DESCRIBES each figure inline, marked
// as `[FIGURE: ...]`. That description lands in the page text, flows into
// fragments unchanged, and indexes in FTS + text vectors through the existing
// path — a described diagram is searchable as text, no new infrastructure.
//
// A media row (schema.sql) then anchors each figure to the fragment holding its
// description and points at its image (a crop where one exists, else the whole
// page image raglit already saved), so a search hit arrives with its figures
// attached. The figure does NOT become its own fragment — a lone caption is
// almost always under the size floor, the exact starvation the floor prevents.

// figurePromptVersion bumps when figureInstruction changes, so frag_recipe marks
// documents re-describable after a prompt change (see fragRecipe).
const figurePromptVersion = 1

// FigurePromptVersion is the current figure-description prompt version, folded
// into recipe hashes (pool + frag_recipe) so a prompt change reprocesses the
// affected documents.
func FigurePromptVersion() int { return figurePromptVersion }

// figureInstruction is appended to the OCR prompt so the VLM inlines a compact
// description of every figure/diagram/chart it sees, in reading order, marked so
// it can be lifted back out into a media row. Kept terse: the description is for
// retrieval, not reproduction.
const figureInstruction = "\n\nFor every figure, diagram, chart, table image, or photo, insert an inline " +
	"description in reading order, on its own line, in the form " +
	"[FIGURE: <what it shows — kind, key elements, any labels/values>]. Do this in " +
	"addition to transcribing the surrounding text."

// figureRE lifts the description text out of a `[FIGURE: ...]` marker (non-greedy
// to the first closing bracket).
var figureRE = regexp.MustCompile(`\[FIGURE:\s*([^\]]*)\]`)

// parseFigureMarkers returns the description of each [FIGURE: ...] marker in text,
// in order. The markers stay in the fragment text (indexed as prose); this only
// reads them out to build media rows.
func parseFigureMarkers(text string) []string {
	ms := figureRE.FindAllStringSubmatch(text, -1)
	if len(ms) == 0 {
		return nil
	}
	out := make([]string, 0, len(ms))
	for _, m := range ms {
		out = append(out, m[1])
	}
	return out
}

// Media-vector space tags: which query a stored figure vector is comparable to.
//   - spaceText: the description, embedded by the text embedder — comparable to a
//     text query (the same space as fragment vectors).
//   - spaceImageAligned: the image, embedded by a model whose JOINT space the text
//     query embedder shares (nomic-vision ↔ nomic-text) — also text-query-comparable.
//   - spaceImage: the image, embedded in a DIFFERENT space (e.g. SigLIP) — stored
//     but NOT comparable to a text query, so the text-query figure search skips
//     it. SearchFiguresByImagePath reads it, embedding a query image with the
//     same image tower.
const (
	spaceText         = "text"
	spaceImageAligned = "image-aligned"
	spaceImage        = "image"
)

// ImageEmbedder embeds a figure IMAGE into a vector (a CLIP-style tower). raglit
// ships nomic-vision (imageembed.go); with none configured, figures fall back to
// embedding their description with the text embedder.
type ImageEmbedder interface {
	EmbedImage(ctx context.Context, mime string, data []byte) ([]float32, error)
	// Aligned reports whether the image vectors share the text query embedder's
	// space, so a text query can cosine against them (true for nomic-vision paired
	// with nomic-text). False → image vectors are stored but not text-searchable.
	Aligned() bool
}

// embedMedia fills each figure's embedding, in place, before the atomic swap:
// the IMAGE via the image embedder when one is configured and the crop is on
// disk, else the DESCRIPTION via the text embedder (same space as fragments, so
// text queries can match). Best-effort — a figure that can't be embedded is still
// stored (searchable inline as text), it just won't appear in figure search.
// emb is the text embedder (nil for none), the same one the caller passes to
// commitDoc.
func (s *Store) embedMedia(ctx context.Context, emb *Embedder, media []stagedMedia) {
	if len(media) == 0 {
		return
	}
	// Image embeddings first (when available); collect the rest for a batched
	// description embedding.
	var descIdx []int
	for i := range media {
		m := &media[i]
		if s.imageEmbedder != nil && m.imagePath != "" {
			if data, err := os.ReadFile(m.imagePath); err == nil {
				if v, err := s.imageEmbedder.EmbedImage(ctx, mimeForExt(filepathExt(m.imagePath)), data); err == nil && len(v) > 0 {
					m.vec = v
					if s.imageEmbedder.Aligned() {
						m.space = spaceImageAligned
					} else {
						m.space = spaceImage
					}
					continue
				}
			}
		}
		if emb != nil && strings.TrimSpace(m.description) != "" {
			descIdx = append(descIdx, i)
		}
	}
	if len(descIdx) == 0 {
		return
	}
	texts := make([]string, len(descIdx))
	for j, i := range descIdx {
		texts[j] = media[i].description
	}
	vecs, err := emb.EmbedDocs(s.withActivity(ctx), texts)
	if err != nil {
		return // best-effort
	}
	for j, i := range descIdx {
		if j < len(vecs) && len(vecs[j]) > 0 {
			media[i].vec, media[i].space = vecs[j], spaceText
		}
	}
}

// FigureHit is one figure matched by SearchFigures: the figure plus where it
// lives, ranked by similarity to the query.
type FigureHit struct {
	MediaID     int64   `json:"media_id"`
	Path        string  `json:"path"`
	Title       string  `json:"title"`
	Page        int     `json:"page"`
	Description string  `json:"description"`
	ImagePath   string  `json:"image_path"`
	FragmentID  int64   `json:"fragment_id"`
	Score       float64 `json:"score"`
}

// SearchFigures is SearchFiguresPath with no path constraint.
func (s *Store) SearchFigures(ctx context.Context, query string, limit int) ([]FigureHit, error) {
	return s.SearchFiguresPath(ctx, query, "", limit)
}

// SearchFiguresPath ranks figures by cosine similarity of the query to each
// figure's embedding, best first, optionally constrained to a path subtree
// (pathPrefix). Only figures whose vector is comparable to a TEXT query are
// considered — the description embedding, and an aligned image embedding
// (nomic-vision, whose space nomic-text shares). Non-aligned image embeddings are
// skipped by a text query: they are only comparable to an image embedded by the
// same tower, so SearchFiguresByImagePath reads them. Requires a text embedder.
func (s *Store) SearchFiguresPath(ctx context.Context, query, pathPrefix string, limit int) ([]FigureHit, error) {
	emb := s.textEmbedder()
	if emb == nil {
		return nil, fmt.Errorf("raglit: SearchFigures needs an embedder (SetEmbedder)")
	}
	if strings.TrimSpace(query) == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 10
	}
	qv, err := emb.EmbedQuery(s.withActivity(ctx), query)
	if err != nil {
		return nil, err
	}
	return s.figuresOverlay(qv, pathPrefix, limit, true, []string{spaceText, spaceImageAligned})
}

// SearchFiguresByImagePath ranks figures by cosine similarity of a QUERY IMAGE
// to each figure's image embedding, best first. The query image is read from
// imagePath and embedded with the configured image tower (SetImageEmbedder),
// and only vectors stored in the space that tower writes are read: space
// 'image' for an unaligned tower (e.g. SigLIP), 'image-aligned' for an aligned
// one. Those are exactly the vectors embedMedia tagged, so a query is only
// ever compared within the space it was embedded into. This is the read path
// for unaligned image vectors, which text queries cannot reach. Requires an
// image embedder; a text embedder is not needed.
func (s *Store) SearchFiguresByImagePath(ctx context.Context, imagePath string, limit int) ([]FigureHit, error) {
	if strings.TrimSpace(imagePath) == "" {
		return nil, nil
	}
	if s.imageEmbedder == nil {
		return nil, fmt.Errorf("raglit: SearchFiguresByImagePath needs an image embedder (SetImageEmbedder)")
	}
	data, err := os.ReadFile(imagePath)
	if err != nil {
		return nil, fmt.Errorf("raglit: SearchFiguresByImagePath: %w", err)
	}
	return s.SearchFiguresByImage(ctx, mimeForExt(filepathExt(imagePath)), data, limit)
}

// SearchFiguresByImage is SearchFiguresByImagePath for an image already in
// memory (mime, raw bytes) rather than a path on disk.
func (s *Store) SearchFiguresByImage(ctx context.Context, mime string, data []byte, limit int) ([]FigureHit, error) {
	if s.imageEmbedder == nil {
		return nil, fmt.Errorf("raglit: SearchFiguresByImagePath needs an image embedder (SetImageEmbedder)")
	}
	if len(data) == 0 {
		return nil, nil
	}
	if limit <= 0 {
		limit = 10
	}
	qv, err := s.imageEmbedder.EmbedImage(s.withActivity(ctx), mime, data)
	if err != nil {
		return nil, err
	}
	if len(qv) == 0 {
		return nil, fmt.Errorf("raglit: SearchFiguresByImagePath: image embedder returned no vector")
	}
	spaces := []string{spaceImage}
	if s.imageEmbedder.Aligned() {
		spaces = []string{spaceImageAligned}
	}
	return s.figuresOverlay(qv, "", limit, true, spaces)
}

// SearchFiguresFusedPath ranks figures by Reciprocal Rank Fusion of the text
// tower and the image tower, for an UNALIGNED image embedder (Aligned() ==
// false). The text side ranks space 'text'/'image-aligned' vectors by the text
// query; the image side ranks space 'image' vectors by the query image, in a
// space a text query cannot reach. Neither ranking alone sees the other's
// vectors, so a figure strong on only one tower can be beaten by one that is
// decent on both. Both sides honor pathPrefix; the pool is over-fetched
// (limit*4) before fusion, as in HybridSearchFiltered.
//
// With an aligned image embedder — or none — there is nothing to fuse: image
// vectors are already text-query-comparable, and SearchFiguresPath reads them.
// This delegates to it untouched, so the shipped default's ranking, scores,
// and embedder calls are exactly as before and no image-query path activates.
func (s *Store) SearchFiguresFusedPath(ctx context.Context, query, mime string, imageData []byte, pathPrefix string, limit int) ([]FigureHit, error) {
	// Delegate before the empty-input guard: an aligned (or absent) image
	// embedder must behave exactly like SearchFiguresPath, even when the
	// caller supplied no image at all.
	if s.imageEmbedder == nil || s.imageEmbedder.Aligned() {
		return s.SearchFiguresPath(ctx, query, pathPrefix, limit)
	}
	if strings.TrimSpace(query) == "" || len(imageData) == 0 {
		return nil, nil
	}
	if limit <= 0 {
		limit = 10
	}
	emb := s.textEmbedder()
	if emb == nil {
		return nil, fmt.Errorf("raglit: SearchFiguresFusedPath needs an embedder (SetEmbedder)")
	}
	pool := limit * 4
	tqv, err := emb.EmbedQuery(s.withActivity(ctx), query)
	if err != nil {
		return nil, err
	}
	textHits, err := s.figuresOverlay(tqv, pathPrefix, pool, true, []string{spaceText, spaceImageAligned})
	if err != nil {
		return nil, err
	}
	iqv, err := s.imageEmbedder.EmbedImage(s.withActivity(ctx), mime, imageData)
	if err != nil {
		return nil, err
	}
	if len(iqv) == 0 {
		return nil, fmt.Errorf("raglit: SearchFiguresFusedPath: image embedder returned no vector")
	}
	imageHits, err := s.figuresOverlay(iqv, pathPrefix, pool, true, []string{spaceImage})
	if err != nil {
		return nil, err
	}
	return fuseFigureRRF(textHits, imageHits, limit), nil
}

// fuseFigureRRF is Reciprocal Rank Fusion of a text-tower and an image-tower
// figure ranking: a figure's score is the sum over each ranked list of
// 1/(rrfK + rank). It mirrors fuseRRF, including its per-document pass, which
// is load-bearing here: media_vectors holds ONE vector per figure, so the two
// towers rank disjoint figure sets and per-figure fusion alone can never give
// any figure both signals. A document therefore also scores by its best rank
// in each list, and its lead figure carries that document score (its other
// figures keep their own single-list scores, never higher). A document found
// by both towers outranks one found top by only one.
func fuseFigureRRF(text, image []FigureHit, limit int) []FigureHit {
	if limit <= 0 {
		limit = 10
	}
	const rrfK = 60.0
	type key struct {
		path string
		id   int64
	}
	fused := map[key]*FigureHit{}
	score := map[key]float64{}
	add := func(list []FigureHit) {
		for rank, h := range list {
			k := key{h.Path, h.MediaID}
			if _, ok := fused[k]; !ok {
				hc := h
				fused[k] = &hc
			}
			score[k] += 1.0 / (rrfK + float64(rank))
		}
	}
	add(text)
	add(image)
	if len(fused) == 0 {
		return nil
	}
	docScore := map[string]float64{}
	for _, list := range [][]FigureHit{text, image} {
		best := map[string]bool{}
		for rank, h := range list {
			if !best[h.Path] {
				best[h.Path] = true
				docScore[h.Path] += 1.0 / (rrfK + float64(rank))
			}
		}
	}
	lead := map[string]key{}
	for k := range fused {
		if l, ok := lead[k.path]; !ok || score[k] > score[l] || (score[k] == score[l] && k.id < l.id) {
			lead[k.path] = k
		}
	}
	out := make([]FigureHit, 0, len(fused))
	for k, h := range fused {
		h.Score = score[k]
		if lead[k.path] == k {
			h.Score = docScore[k.path]
		}
		out = append(out, *h)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		return out[i].MediaID < out[j].MediaID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// SearchFiguresOwnLayer is SearchFiguresPath over this layer's own documents
// only — for sibling fan-out, where the caller's layer already covers the parent.
func (s *Store) SearchFiguresOwnLayer(ctx context.Context, query, pathPrefix string, limit int) ([]FigureHit, error) {
	emb := s.textEmbedder()
	if emb == nil {
		return nil, fmt.Errorf("raglit: SearchFigures needs an embedder (SetEmbedder)")
	}
	if strings.TrimSpace(query) == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 10
	}
	qv, err := emb.EmbedQuery(s.withActivity(ctx), query)
	if err != nil {
		return nil, err
	}
	return s.figuresOverlay(qv, pathPrefix, limit, false, []string{spaceText, spaceImageAligned})
}

// figuresOverlay is the branch overlay for figures, the same shape as the
// vector one: this layer's figures, then the parent's for documents this layer
// does not shadow (when overlay is set).
func (s *Store) figuresOverlay(qv []float32, pathPrefix string, limit int, overlay bool, spaces []string) ([]FigureHit, error) {
	hits, err := s.figuresLocal(qv, pathPrefix, limit, spaces)
	if err != nil || !overlay || s.parent == nil {
		return hits, err
	}
	shadow, err := s.shadowedPaths()
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, pp := range s.parentPrefixes(pathPrefix) {
		phits, err := s.parent.figuresOverlay(qv, pp, limit, true, spaces)
		if err != nil {
			return nil, err
		}
		for _, h := range phits {
			bp, ok := s.fromParent(h.Path)
			if !ok || shadow[bp] || !s.admitParent(bp, pathPrefix) {
				continue
			}
			if s.worktree() {
				k := fmt.Sprintf("%s\x00%d", bp, h.MediaID)
				if seen[k] {
					continue
				}
				seen[k] = true
			}
			h.Path = bp
			hits = append(hits, h)
		}
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits, nil
}

// figuresLocal ranks this layer's own figure vectors, restricted to the given
// media-vector spaces — the only spaces qv is comparable to.
func (s *Store) figuresLocal(qv []float32, pathPrefix string, limit int, spaces []string) ([]FigureHit, error) {
	if len(spaces) == 0 {
		return nil, nil
	}
	pred, pargs := pathPredicate(pathPrefix)
	if pred != "" {
		pred = " AND " + pred
	}
	in := strings.Repeat("?,", len(spaces))
	in = in[:len(in)-1]
	args := make([]any, 0, len(spaces)+len(pargs))
	for _, sp := range spaces {
		args = append(args, sp)
	}
	args = append(args, pargs...)
	rows, err := s.db.Query(
		`SELECT m.id, d.path, d.title, m.page, m.description, m.image_path,
		        COALESCE(m.fragment_id, 0), `+fromFileSQL+`, mv.vec
		 FROM media_vectors mv
		 JOIN media m ON m.id = mv.media_id
		 JOIN documents d ON d.id = m.doc_id
		 WHERE mv.space IN (`+in+`)`+pred, args...)
	if err != nil {
		return nil, fmt.Errorf("raglit: searchfigures: %w", err)
	}
	defer rows.Close()
	type ranked struct {
		h        FigureHit
		fromFile bool
	}
	var rankedHits []ranked
	for rows.Next() {
		var r ranked
		var blob []byte
		if err := rows.Scan(&r.h.MediaID, &r.h.Path, &r.h.Title, &r.h.Page, &r.h.Description, &r.h.ImagePath, &r.h.FragmentID, &r.fromFile, &blob); err != nil {
			return nil, err
		}
		r.h.Score = float64(dot(qv, decodeVec(blob)))
		rankedHits = append(rankedHits, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.SliceStable(rankedHits, func(i, j int) bool { return rankedHits[i].h.Score > rankedHits[j].h.Score })
	// Omit gone documents before the limit, as search does (prune.go), so a
	// gone figure does not starve the page of present ones.
	seen := map[string]bool{}
	gone := map[string]bool{}
	var hits []FigureHit
	for _, r := range rankedHits {
		if len(hits) == limit {
			break
		}
		if !seen[r.h.Path] {
			seen[r.h.Path] = true
			gone[r.h.Path] = s.goneByPath(r.h.Path, r.fromFile)
		}
		if !gone[r.h.Path] {
			hits = append(hits, r.h)
		}
	}
	return hits, nil
}

// filepathExt returns the lowercased extension (without the dot) of a path, for
// mimeForExt — avoids importing path/filepath just for Ext here.
func filepathExt(p string) string {
	for i := len(p) - 1; i >= 0 && p[i] != '/'; i-- {
		if p[i] == '.' {
			return p[i+1:]
		}
	}
	return ""
}

// extractMedia turns the [FIGURE: ...] markers in the finalized fragments into
// media rows, anchored to the fragment (by index) that holds each marker. The
// image is the fragment's page image (the whole-page fallback: a figure whose
// crop is the page still beats no media object); precise per-figure crops are a
// later tier (see docs/design/fragmenters.md §3b). Ord is document-global.
func extractMedia(frags []stagedFrag, provenance []stagedPage) []stagedMedia {
	pageImg := map[int]string{}
	for _, p := range provenance {
		if p.imgPath != "" {
			pageImg[p.page] = p.imgPath
		}
	}
	var out []stagedMedia
	ord := 0
	for i, f := range frags {
		for _, desc := range parseFigureMarkers(f.text) {
			out = append(out, stagedMedia{
				fragIdx: i, page: f.page, ord: ord,
				kind: "figure", imagePath: pageImg[f.page], description: desc,
			})
			ord++
		}
	}
	return out
}
