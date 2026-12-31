package raglit

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Branch storage.
//
// A branch Store (parent != nil) overlays branch-over-parent at DOCUMENT grain:
// a doc written to the branch, or tombstoned in it, shadows the parent's; every
// other parent doc shows through. Writes go to the branch only — the parent is
// untouched (copy-on-write). The branch stores just its diffs (changed/added
// docs + tombstones), so forking is cheap and a branch reflects only what it
// changed. Overlaid: FTS, vector and hybrid search, figures, DocReview, page
// images and layouts. BranchDiff lists what a branch changed; merge is not
// built — see docs/design/daemon-stack.md P6.

// shadowedPaths is the set of parent doc paths hidden by this branch: docs the
// branch has its own copy of, plus tombstoned (deleted-in-branch) paths.
func (s *Store) shadowedPaths() (map[string]bool, error) {
	ctx := context.Background()
	m := map[string]bool{}
	paths, err := s.q.ListDocumentPaths(ctx)
	if err != nil {
		return nil, err
	}
	for _, p := range paths {
		m[p] = true
	}
	ts, err := s.q.ListTombstones(ctx)
	if err != nil {
		return nil, err
	}
	for _, p := range ts {
		m[p] = true
	}
	return m, nil
}

// Search is SearchPath with no path constraint.
func (s *Store) Search(query string, limit int) ([]Hit, error) {
	return s.SearchPath(query, "", limit)
}

// SearchPath overlays branch-over-parent: branch hits, then parent hits whose doc
// is not shadowed, re-ranked by score and truncated to limit — optionally
// constrained to a path subtree (pathPrefix). A non-branch store (parent == nil)
// is just its local FTS.
func (s *Store) SearchPath(query, pathPrefix string, limit int) ([]Hit, error) {
	return s.SearchFiltered(query, SearchFilter{PathPrefix: pathPrefix}, limit)
}

// SearchFiltered is SearchPath constrained by a SearchFilter. Each layer applies
// the filter in its own WHERE, before its limit. A branch's own copy of a
// document shadows the parent's whether or not the copy qualifies, so a parent
// row whose tags or fields the branch has since changed cannot answer for it.
func (s *Store) SearchFiltered(query string, f SearchFilter, limit int) ([]Hit, error) {
	// Over-fetch, because collapsing readings of one source removes rows: asking
	// for exactly `limit` and then dropping the duplicate account of a hearing
	// returns fewer answers than were asked for, which reads as a thinner corpus
	// rather than as a tidier one.
	fetch := limit
	if fetch > 0 {
		fetch *= 2
	}
	hits, err := s.searchLocal(query, f, fetch)
	if err != nil {
		return hits, err
	}
	if s.parent == nil {
		return s.collapseReadings(hits, limit), nil
	}
	s.touchAccess()
	shadow, err := s.shadowedPaths()
	if err != nil {
		return nil, err
	}
	hits, err = s.overlayHits(hits, f, shadow, func(pf SearchFilter) ([]Hit, error) {
		return s.parent.SearchFiltered(query, pf, fetch)
	})
	if err != nil {
		return nil, err
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
	return s.collapseReadings(hits, limit), nil
}

// indexedReadingsOf is the readings of a source that a search could actually
// return — those whose document is in the index.
//
// A reading with no document cannot answer anything, so letting one govern
// removes the source from the corpus: the recording's hit is dropped in favour
// of a transcript that is not there. That is the "absent and quiet" failure in
// its purest form, and it is why adoption MOVES the words into the source's
// document rather than merely recording where better words live.
func (s *Store) indexedReadingsOf(src string) []Reading {
	all, err := s.ReadingsOfSource(src)
	if err != nil {
		return nil
	}
	out := make([]Reading, 0, len(all))
	for _, r := range all {
		if h, err := s.DocumentHash(r.DocPath); err == nil && h != "" {
			out = append(out, r)
			continue
		}
		// DocumentHash is empty for a document that exists but was never hashed,
		// so fall back to asking whether the row is there at all.
		var n int
		if s.db.QueryRow(`SELECT COUNT(*) FROM documents WHERE path = ?`, r.DocPath).Scan(&n) == nil && n > 0 {
			out = append(out, r)
		}
	}
	return out
}

// collapseReadings keeps one hit per SOURCE — the reading that governs — and
// then truncates to the caller's limit.
//
// After the overlay and the re-rank, so a branch's reading and its parent's are
// weighed against each other rather than each surviving its own half of the
// merge. See CollapseToAuthoritative for why ranking must not decide.
func (s *Store) collapseReadings(hits []Hit, limit int) []Hit {
	hits = CollapseToAuthoritative(hits,
		func(doc string) (Reading, bool) { r, ok, _ := s.ReadingFor(doc); return r, ok },
		func(src string) []Reading { return s.indexedReadingsOf(src) },
		s.authority)
	if limit > 0 && len(hits) > limit {
		hits = hits[:limit]
	}
	return s.attachTrust(hits)
}

// attachTrust hangs each surviving hit's reading on it, so a result says how far
// it can be relied on and about what.
//
// AFTER the truncation, so the lookup is bounded by the caller's limit rather
// than by the over-fetch — the collapse asks for limit*2 and this would otherwise
// pay for rows nobody sees. Cached per document because a document contributes
// several fragments to one result set and they share a reading.
//
// A document with no reading gets nil, and nil is not "trustworthy": see
// HitTrust.Caveat, which says so out loud rather than rendering an empty caveat.
func (s *Store) attachTrust(hits []Hit) []Hit {
	seen := map[string]*HitTrust{}
	for i := range hits {
		t, ok := seen[hits[i].Path]
		if !ok {
			if r, found, _ := s.ReadingFor(hits[i].Path); found {
				facets := r.Trust()
				t = &HitTrust{
					Method: r.Method, Level: r.Level, DescribedPct: r.DescribedPct,
					Facets: facets, Summary: r.TrustSummary(), RuledBy: r.RuledBy,
				}
			}
			seen[hits[i].Path] = t
		}
		hits[i].Trust = t
	}
	return hits
}

// Documents overlays: branch docs, then parent docs not shadowed.
func (s *Store) Documents() ([]DocSummary, error) {
	docs, err := s.documentsLocal()
	if err != nil {
		return docs, err
	}
	// Omit gone documents from this layer (prune.go). Parent docs pass
	// through the parent's own Documents(), which applies the same rule
	// before their paths are translated.
	docs = s.dropGoneDocs(docs)
	if s.parent == nil {
		return docs, nil
	}
	shadow, err := s.shadowedPaths()
	if err != nil {
		return nil, err
	}
	pdocs, err := s.parent.Documents()
	if err != nil {
		return nil, err
	}
	for _, pd := range pdocs {
		if bp, ok := s.fromParent(pd.Path); ok && !shadow[bp] {
			pd.Path = bp
			docs = append(docs, pd)
		}
	}
	return docs, nil
}

// MatchDocuments overlays: branch matches, then parent matches not shadowed.
func (s *Store) MatchDocuments(ref string) ([]DocRef, error) {
	local, err := s.matchDocumentsLocal(ref)
	if err != nil || s.parent == nil {
		return local, err
	}
	shadow, err := s.shadowedPaths()
	if err != nil {
		return nil, err
	}
	if !s.worktree() {
		pmatch, err := s.parent.MatchDocuments(ref)
		if err != nil {
			return nil, err
		}
		for _, d := range pmatch {
			if !shadow[d.Path] {
				local = append(local, d)
			}
		}
		return local, nil
	}
	// A worktree branch asks the parent for the translated ref, for the ref
	// itself when it is not a branch path (a file name, a fragment of a path),
	// and for the part after the root when the ref starts inside the root's
	// own name ("wt/src/b.md" for root /x/wt). It keeps what still matches the
	// ref in branch paths: a main-checkout path must not resolve through a
	// worktree.
	ref = strings.TrimSpace(ref)
	var refs []string
	if pr, ok := s.toParent(ref); ok && pr != ref {
		refs = append(refs, pr)
	}
	refs = append(refs, ref)
	lref := strings.ToLower(ref)
	lroot := strings.ToLower(s.root)
	// The longest overlap leaves the shortest tail; its parent matches cover
	// those of every shorter overlap, and the filter below drops the extra.
	for i := len(ref) - 1; i > 0; i-- {
		if ref[i] == '/' && strings.HasSuffix(lroot, lref[:i]) {
			refs = append(refs, ref[i:])
			break
		}
	}
	seen := map[string]bool{}
	for _, r := range refs {
		pmatch, err := s.parent.MatchDocuments(r)
		if err != nil {
			return nil, err
		}
		for _, d := range pmatch {
			bp, ok := s.fromParent(d.Path)
			if !ok || shadow[bp] || seen[bp] {
				continue
			}
			if bp != ref && !strings.Contains(strings.ToLower(bp), lref) && !strings.Contains(strings.ToLower(d.Title), lref) {
				continue
			}
			seen[bp] = true
			d.Path = bp
			local = append(local, d)
		}
	}
	return local, nil
}

// DocText returns a document's indexed text with no offset or query. It is the
// long-standing read and is exactly DocTextOpts with zero options.
func (s *Store) DocText(exactPath string, from, to, maxChars int) (DocContent, error) {
	return s.DocTextOpts(exactPath, from, to, maxChars, DocContentOpts{})
}

// DocTextOpts is DocText with the optional read modifiers: a character offset
// into the joined text (Offset) and a query-within-document (Query). It overlays
// the same way as DocText: the branch's copy if present, else (unless
// tombstoned) the parent's.
func (s *Store) DocTextOpts(exactPath string, from, to, maxChars int, opts DocContentOpts) (DocContent, error) {
	local, err := s.docTextLocal(exactPath, from, to, maxChars, opts)
	if err == nil || s.parent == nil {
		return local, err
	}
	// Not in the branch — fall through to parent unless the path is tombstoned.
	ts, terr := s.q.ListTombstones(context.Background())
	if terr != nil {
		return DocContent{}, terr
	}
	for _, t := range ts {
		if t == exactPath {
			return DocContent{}, err // deleted-in-branch: stays "no document"
		}
	}
	if !s.worktree() {
		return s.parent.DocTextOpts(exactPath, from, to, maxChars, opts)
	}
	pp, ok := s.toParent(exactPath)
	if !ok {
		return DocContent{}, err
	}
	if _, shown := s.parent.viewHash(pp); !shown {
		return DocContent{}, err // the error names the branch path, not the parent's
	}
	out, err := s.parent.DocTextOpts(pp, from, to, maxChars, opts)
	if err != nil {
		return out, err
	}
	out.Path = exactPath
	return out, nil
}

// DeleteDocument removes a document from THIS store and, when it's a branch, marks
// the path tombstoned so the parent's version stops showing through the overlay.
//
// page_readings keys on the path with no foreign key, so the cascade from
// documents does not reach it; it is handled here, in the same transaction.
// Machine readings (source = 'machine') are dropped: they are regenerable on
// re-ingest. Person-made readings (source != 'machine') are retained, stamped
// with the document's content_hash at removal time so a later re-ingest can
// tell whether they still apply to the same content.
// The whole removal is one transaction that takes the write lock first.
func (s *Store) DeleteDocument(path string) error {
	ctx := context.Background()
	// Every statement of the removal runs in one BEGIN IMMEDIATE transaction,
	// so it takes the write lock up front and waits under busy_timeout like any
	// writer. In a deferred transaction the first DELETE read before it wrote:
	// its prepare connects fragments_fts, and FTS5 reads its config then (see
	// Open). The write then failed with SQLITE_BUSY at once whenever an ingest
	// worker held the write lock. Tags held for a document that never
	// committed go with it (the document's own tags went with its row), so does
	// a branch's stat for a document it showed from the parent, and the
	// tombstone hides a parent's version. The tombstone is harmless on a
	// non-branch store.
	return s.writeTx(ctx, func(tx *sql.Conn) error {
		// Capture the hash before the document row goes: retained
		// person-made readings are stamped with the hash at removal time.
		var hash sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT content_hash FROM documents WHERE path = ?`, path).Scan(&hash); err != nil && err != sql.ErrNoRows {
			return err
		}
		if err := gq(tx).DeleteDocumentByPath(ctx, path); err != nil {
			return err
		}
		if hash.Valid {
			if _, err := tx.ExecContext(ctx,
				`UPDATE page_readings SET content_hash = ? WHERE doc = ? AND source != 'machine'`, hash.String, path); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM page_readings WHERE doc = ? AND source = 'machine'`, path); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM pending_tags WHERE path = ?`, path); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM branch_stats WHERE path = ?`, path); err != nil {
			return err
		}
		return gq(tx).InsertTombstone(ctx, path)
	})
}

// BranchChange is one document a branch differs from its parent on.
type BranchChange struct {
	Path       string `json:"path"`
	Change     string `json:"change"` // "added", "changed", "same" (a copy with the parent's bytes) or "deleted"
	Hash       string `json:"hash,omitempty"`
	ParentHash string `json:"parent_hash,omitempty"`
	Title      string `json:"title,omitempty"`
}

// BranchDiff lists the documents this branch holds or deleted, against what its
// parent shows now (the parent's own overlay, if it is a branch too). Compared
// by content hash; a document with no hash on either side counts as "changed".
// A tombstone for a path the parent does not show is left out: it hides
// nothing. A non-branch store has no diff.
func (s *Store) BranchDiff() ([]BranchChange, error) {
	if s.parent == nil {
		return nil, nil
	}
	rows, err := s.db.Query(`SELECT path, content_hash, title FROM documents ORDER BY path`)
	if err != nil {
		return nil, fmt.Errorf("raglit: branch diff: %w", err)
	}
	defer rows.Close()
	var out []BranchChange
	own := map[string]bool{}
	for rows.Next() {
		var c BranchChange
		if err := rows.Scan(&c.Path, &c.Hash, &c.Title); err != nil {
			return nil, err
		}
		own[c.Path] = true
		ph, ok := s.parentViewHash(c.Path)
		switch {
		case !ok:
			c.Change = "added"
		case c.Hash != "" && c.Hash == ph:
			c.Change, c.ParentHash = "same", ph
		default:
			c.Change, c.ParentHash = "changed", ph
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	ts, err := s.q.ListTombstones(context.Background())
	if err != nil {
		return nil, err
	}
	sort.Strings(ts)
	for _, p := range ts {
		if own[p] {
			continue
		}
		if ph, ok := s.parentViewHash(p); ok {
			out = append(out, BranchChange{Path: p, Change: "deleted", ParentHash: ph})
		}
	}
	return out, nil
}

// viewHash is the content hash of path as this store shows it through its
// overlay, and whether it shows the path at all. Each layer translates the path
// for its own parent.
func (s *Store) viewHash(path string) (string, bool) {
	var h string
	err := s.db.QueryRow(`SELECT content_hash FROM documents WHERE path = ?`, path).Scan(&h)
	if err == nil {
		return h, true
	}
	var n int
	if s.db.QueryRow(`SELECT COUNT(*) FROM tombstones WHERE path = ?`, path).Scan(&n) == nil && n > 0 {
		return "", false
	}
	if s.parent == nil {
		return "", false
	}
	return s.parentViewHash(path)
}

// parentViewHash is viewHash in the parent for branch path path, translated.
func (s *Store) parentViewHash(path string) (string, bool) {
	pp, ok := s.toParent(path)
	if !ok {
		return "", false
	}
	return s.parent.viewHash(pp)
}

// ── branch metadata (branch.json in the branch's scoped Home) ───────────

// BranchMeta records a branch's lineage + access times. Stored as branch.json in
// the branch's scoped Home; absent for non-branch indexes.
//
// Parent is an index name for a Registry branch and the parent's home directory
// for one opened with OpenBranch. Root and ParentRoot are the worktree's and
// the main checkout's directories (OpenBranch); empty for a branch that does no
// path translation.
//
// Fields:
//   - Parent: the parent index (name or home directory, see above).
//   - Root: the worktree directory this branch indexes; empty without path translation.
//   - ParentRoot: the main checkout directory the parent indexes; empty without path translation.
//   - CreatedAt: when the branch was forked, in Unix nanoseconds.
//   - LastAccessedAt: when the branch was last read, in Unix nanoseconds. Updated
//     at most once a minute, so it can lag a real query by up to that long.
type BranchMeta struct {
	Parent         string `json:"parent"`
	Root           string `json:"root,omitempty"`
	ParentRoot     string `json:"parent_root,omitempty"`
	CreatedAt      int64  `json:"created_at"`
	LastAccessedAt int64  `json:"last_accessed_at"`
}

// ReadBranch reads home's branch.json without opening the index. ok is false,
// with a nil error, when the home has no branch.json (a plain index). An
// unreadable or malformed branch.json is an error, so a caller does not take a
// damaged branch for a plain index.
func ReadBranch(home Home) (BranchMeta, bool, error) {
	if m, ok := readBranchMeta(home); ok {
		return m, true, nil
	}
	b, err := os.ReadFile(branchMetaPath(home))
	if errors.Is(err, fs.ErrNotExist) {
		return BranchMeta{}, false, nil
	}
	if err != nil {
		return BranchMeta{}, false, fmt.Errorf("raglit: read branch.json: %w", err)
	}
	var m BranchMeta
	if err := json.Unmarshal(b, &m); err != nil {
		return BranchMeta{}, false, fmt.Errorf("raglit: read branch.json: %w", err)
	}
	return m, true, nil
}

func branchMetaPath(home Home) string { return filepath.Join(string(home), "branch.json") }

// readBranchMeta reads a home's branch.json; ok is false for a non-branch index.
func readBranchMeta(home Home) (BranchMeta, bool) {
	b, err := os.ReadFile(branchMetaPath(home))
	if err != nil {
		return BranchMeta{}, false
	}
	var m BranchMeta
	if json.Unmarshal(b, &m) != nil {
		return BranchMeta{}, false
	}
	return m, true
}

// writeBranchMeta replaces a home's branch.json through a temp file and a
// rename, so a reader (OpenBranch, GCBranches) never sees a partial file and
// a crash mid-write leaves the old one.
func writeBranchMeta(home Home, m BranchMeta) error {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(string(home), ".branch.json.*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp, 0o644)
	}
	if err == nil {
		err = os.Rename(tmp, branchMetaPath(home))
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

// touchBranchMeta records a branch's last_accessed_at, throttled to at most once
// a minute so per-query reads don't rewrite branch.json constantly.
func touchBranchMeta(home Home) {
	if m, ok := readBranchMeta(home); ok {
		now := time.Now().UnixNano()
		if now-m.LastAccessedAt < int64(time.Minute) {
			return
		}
		m.LastAccessedAt = now
		_ = writeBranchMeta(home, m)
	}
}

// touchAccess records a read against this store when it's a branch (last-access
// reflects real queries, not the worker loop's Get calls).
func (s *Store) touchAccess() {
	if s.parent != nil {
		touchBranchMeta(s.home)
	}
}
