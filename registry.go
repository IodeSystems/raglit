package raglit

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// Registry manages a SET of named indexes. Two storage layouts:
//
//   - single-home (OpenRegistry): all indexes live in one Home as sibling sqlite
//     files sharing its originals/ + pages/ — "default" is index.sqlite, any other
//     name is index-<name>.sqlite. This is the embedded/project layout.
//   - scoped (OpenScopedRegistry): each index is its OWN Home under
//     <root>/indexes/<name>/ (own index.sqlite + originals/ + pages/), fully
//     isolated. This is the DAEMON's multi-index layout — and the substrate for
//     branch storage (a branch is a scoped store layered over a parent).
type Registry struct {
	home          Home   // single-home mode
	scopedRoot    string // scoped mode: indexes at <scopedRoot>/indexes/<name>; "" = single-home
	mu            sync.Mutex
	stores        map[string]*Store
	embedder      *Embedder
	// embedderFor, when set, builds the embedder one index's SEARCH embeds
	// its queries with. It takes the index name and resolves the model itself
	// (Config.EmbedModelFor: the index's own embed_model, else the project
	// default), so an index that names a model gets a query vector from that
	// model, and an index that does not gets the project default — unchanged
	// from today. It returns nil for an index that resolves to no model, in
	// which case getLocked falls back to the registry's embedder (the project
	// default), keeping such an index exactly as it was before. Set alongside
	// SetEmbedder; without it every index shares the one embedder.
	embedderFor func(indexName string) *Embedder
	imageEmbedder ImageEmbedder
	identifier    *Identifier
	keys          *KeyStore // API tokens and session keys; nil = none
	// admin owns every index without an acl.json; "" = access control off.
	// See acl.go.
	admin string
	// registerMu serializes RegisterProject (project.go).
	registerMu sync.Mutex
}

// OpenRegistry prepares a single-home registry (all indexes as sqlite siblings
// in one home).
func OpenRegistry(home Home) (*Registry, error) {
	if err := home.Ensure(); err != nil {
		return nil, err
	}
	return &Registry{home: home, stores: map[string]*Store{}}, nil
}

// OpenScopedRegistry prepares a registry whose indexes are each their own Home
// under <root>/indexes/<name>/ — the daemon's scoped, per-index storage.
func OpenScopedRegistry(root string) (*Registry, error) {
	if err := os.MkdirAll(filepath.Join(root, "indexes"), 0o755); err != nil {
		return nil, fmt.Errorf("raglit: create scoped root: %w", err)
	}
	return &Registry{scopedRoot: root, stores: map[string]*Store{}}, nil
}

// indexHome is the scoped Home for a named index (scoped mode only).
func (r *Registry) indexHome(name string) Home {
	return Home(filepath.Join(r.scopedRoot, "indexes", name))
}

// SetEmbedder makes every index (already open or opened later) embed on ingest.
func (r *Registry) SetEmbedder(e *Embedder) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.embedder = e
	for _, s := range r.stores {
		s.SetEmbedder(e)
	}
}

// SetEmbedderFor gives the registry the per-index search-embedder factory. It is
// the search counterpart of the ingest path's per-index resolution
// (Config.EmbedModelFor, applied by buildWorker): an index that names its own
// embed_model embeds its queries with that model, and an index that does not
// keeps the project default. It applies to indexes opened LATER and to ones
// already open, so a factory set after startup re-resolves on next open. When
// the factory returns nil for an index, getLocked falls back to the registry's
// embedder.
func (r *Registry) SetEmbedderFor(f func(indexName string) *Embedder) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.embedderFor = f
}

// SetImageEmbedder makes every index (already open or opened later) embed FIGURE
// IMAGES on ingest (else figures embed their description). nil disables it.
func (r *Registry) SetImageEmbedder(ie ImageEmbedder) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.imageEmbedder = ie
	for _, s := range r.stores {
		s.SetImageEmbedder(ie)
	}
}

// SetIdentifier makes every index (already open or opened later) caption its
// ingested documents (identity.go). nil disables it.
func (r *Registry) SetIdentifier(id *Identifier) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.identifier = id
	for _, s := range r.stores {
		s.SetIdentifier(id)
	}
}

// SetKeyStore gives the registry the keys whose principals its access checks
// resolve (keys.go).
func (r *Registry) SetKeyStore(ks *KeyStore) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.keys = ks
}

// Keys is the registry's key store, nil when none is set.
func (r *Registry) Keys() *KeyStore {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.keys
}

// HasIdentifier reports whether an identity model is configured: captions,
// tags and field extraction need one.
func (r *Registry) HasIdentifier() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.identifier != nil
}

// Scoped reports whether the registry keeps one directory per index (the
// daemon's layout) rather than a single home.
func (r *Registry) Scoped() bool { return r.scopedRoot != "" }

// Get opens (once, then caches) the named index, creating it if absent.
func (r *Registry) Get(name string) (*Store, error) {
	name = normalizeIndexName(name)
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.getLocked(name)
}

// Existing opens an index only if its storage is already there, and never
// creates one.
//
// Get creates on demand, which is right for ingest — POST /ingest to a new index
// name should make it — and WRONG for anything that walks a list of names. The
// worker loops do exactly that: they take reg.Names(), then Get each one in
// turn. Delete a branch while that pass is in flight and the loop reaches a name
// whose directory has just gone, Get recreates the whole index, and the thing
// that was deleted is back — empty, listed everywhere, and impossible to remove
// while the daemon runs.
//
// Observed, not theorised: a branch deleted through the UI returned ok, and its
// index.sqlite was recreated within the same second by the round-robin.
//
// Single-home mode has no such race — DeleteIndex and DeleteBranch both refuse
// without scoped storage — so there it is Get.
func (r *Registry) Existing(name string) (*Store, error) {
	name = normalizeIndexName(name)
	if r.scopedRoot != "" {
		r.mu.Lock()
		_, cached := r.stores[name]
		r.mu.Unlock()
		// A cached store is live regardless: its handle is already open, and
		// re-stat'ing would only reintroduce the race for the caller holding it.
		if !cached {
			if _, err := os.Stat(string(r.indexHome(name))); err != nil {
				return nil, fmt.Errorf("raglit: no index %q", name)
			}
		}
	}
	return r.Get(name)
}

// getLocked opens (once, then caches) the named index; the caller holds r.mu. In
// scoped mode a branch (it has a branch.json) is wired to its parent so reads
// overlay branch-over-parent.
func (r *Registry) getLocked(name string) (*Store, error) {
	if s, ok := r.stores[name]; ok {
		return s, nil
	}
	var s *Store
	var err error
	if r.scopedRoot != "" {
		home := r.indexHome(name)
		s, err = OpenHome(home)
		if err != nil {
			return nil, err
		}
		if meta, ok := readBranchMeta(home); ok {
			if p, perr := r.getLocked(normalizeIndexName(meta.Parent)); perr == nil {
				s.SetParent(p)
			}
		}
	} else {
		s, err = OpenIndex(r.home, name)
		if err != nil {
			return nil, err
		}
	}
	// Per-index search embedder: resolve this index's model and build its
	// embedder, falling back to the registry's (project-default) embedder when
	// the factory gives none. Without a factory every index shares the one
	// project-default embedder — unchanged from before per-index models.
	if r.embedderFor != nil {
		if e := r.embedderFor(name); e != nil {
			s.SetEmbedder(e)
		} else if r.embedder != nil {
			s.SetEmbedder(r.embedder)
		}
	} else if r.embedder != nil {
		s.SetEmbedder(r.embedder)
	}
	if r.imageEmbedder != nil {
		s.SetImageEmbedder(r.imageEmbedder)
	}
	if r.identifier != nil {
		s.SetIdentifier(r.identifier)
	}
	r.stores[name] = s
	return s, nil
}

// Names lists the indexes present on disk (always including "default"), plus any
// opened this session, sorted.
func (r *Registry) Names() []string {
	set := map[string]bool{"default": true}
	if r.scopedRoot != "" {
		// Scoped: each subdir of <root>/indexes/ is an index.
		if entries, err := os.ReadDir(filepath.Join(r.scopedRoot, "indexes")); err == nil {
			for _, e := range entries {
				if e.IsDir() {
					set[e.Name()] = true
				}
			}
		}
	} else if entries, err := os.ReadDir(string(r.home)); err == nil {
		for _, e := range entries {
			n := e.Name()
			if strings.HasPrefix(n, "index-") && strings.HasSuffix(n, ".sqlite") {
				set[strings.TrimSuffix(strings.TrimPrefix(n, "index-"), ".sqlite")] = true
			}
		}
	}
	r.mu.Lock()
	for n := range r.stores {
		set[n] = true
	}
	r.mu.Unlock()
	out := make([]string, 0, len(set))
	for n := range set {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// ── branch operations (scoped registries only) ──────────────────────────

// BranchInfo describes a branch for listing: lineage, age, last access, and its
// LOCAL document count (the branch's own diffs over the parent).
type BranchInfo struct {
	Name           string `json:"name"`
	Parent         string `json:"parent"`
	CreatedAt      int64  `json:"created_at"`
	LastAccessedAt int64  `json:"last_accessed_at"`
	Documents      int    `json:"documents"`
}

// ForkBranch creates a branch index `name` whose reads overlay `parent`
// (copy-on-write). Errors if the name is taken, the parent is unknown, or this
// is not a scoped registry.
func (r *Registry) ForkBranch(name, parent string) error {
	if r.scopedRoot == "" {
		return fmt.Errorf("raglit: branches require a scoped daemon (no --home)")
	}
	name, parent = normalizeIndexName(name), normalizeIndexName(parent)
	if name == parent {
		return fmt.Errorf("raglit: a branch cannot be its own parent")
	}
	home := r.indexHome(name)
	if _, ok := readBranchMeta(home); ok {
		return fmt.Errorf("raglit: branch %q already exists", name)
	}
	if fi, err := os.Stat(home.IndexPath()); err == nil && fi.Size() > 0 {
		return fmt.Errorf("raglit: index %q already exists (not a branch)", name)
	}
	// Parent must resolve.
	if _, err := r.Get(parent); err != nil {
		return fmt.Errorf("raglit: parent %q: %w", parent, err)
	}
	if err := home.Ensure(); err != nil {
		return err
	}
	now := time.Now().UnixNano()
	if err := writeBranchMeta(home, BranchMeta{Parent: parent, CreatedAt: now, LastAccessedAt: now}); err != nil {
		return err
	}
	_, err := r.Get(name) // open now so the overlay is wired
	return err
}

// DeleteBranch closes and removes a branch (its scoped storage), leaving the
// parent untouched. Errors if `name` is not a branch.
// DeleteIndex removes an index entirely — its store, its directory, its
// originals and its pages.
//
// THE POOL IS NOT TOUCHED, and that is the whole point of the split. The pool
// cost LLM calls (extract/OCR/segment/embed) and is shared by every index; an
// index is the cheap part, rebuildable FROM the pool without a single model
// call. Deleting the expensive half to reclaim the cheap one would turn a
// cleanup into a re-embedding bill, so index lifetime is the caller's business
// and pool lifetime belongs to Pool.GC.
//
// Refuses an index that a branch is layered over: a branch reads
// branch-over-parent, so removing the parent leaves it reading half a
// conversation with no way to say which half is missing.
func (r *Registry) DeleteIndex(name string) error {
	if r.scopedRoot == "" {
		return fmt.Errorf("raglit: deleting an index requires the daemon's scoped storage (no --home)")
	}
	name = normalizeIndexName(name)
	if name == "default" {
		return fmt.Errorf("raglit: refusing to delete the default index")
	}
	home := r.indexHome(name)
	if _, err := os.Stat(string(home)); err != nil {
		return fmt.Errorf("raglit: no index %q", name)
	}
	for _, other := range r.Names() {
		if other == name {
			continue
		}
		if meta, ok := readBranchMeta(r.indexHome(other)); ok && normalizeIndexName(meta.Parent) == name {
			return fmt.Errorf("raglit: %q is the parent of branch %q — delete the branch first", name, other)
		}
	}
	r.mu.Lock()
	if s, ok := r.stores[name]; ok {
		s.Close()
		delete(r.stores, name)
	}
	r.mu.Unlock()
	return os.RemoveAll(string(home))
}

func (r *Registry) DeleteBranch(name string) error {
	if r.scopedRoot == "" {
		return fmt.Errorf("raglit: branches require a scoped daemon (no --home)")
	}
	name = normalizeIndexName(name)
	home := r.indexHome(name)
	if _, ok := readBranchMeta(home); !ok {
		return fmt.Errorf("raglit: %q is not a branch", name)
	}
	r.mu.Lock()
	if s, ok := r.stores[name]; ok {
		s.Close()
		delete(r.stores, name)
	}
	r.mu.Unlock()
	return os.RemoveAll(string(home))
}

// ExclusiveHashes is the source-file hashes held by the indexes in names and by
// no other index on this daemon: what can leave the shared pool without costing
// another index its reuse, and without one project learning about another's
// files.
func (r *Registry) ExclusiveHashes(names []string) ([]string, error) {
	mine := map[string]bool{}
	for _, n := range names {
		hs, err := r.indexHashes(n)
		if err != nil {
			return nil, err
		}
		for _, h := range hs {
			mine[h] = true
		}
	}
	for _, n := range r.Names() {
		if slices.Contains(names, n) {
			continue
		}
		hs, err := r.indexHashes(n)
		if err != nil {
			return nil, err
		}
		for _, h := range hs {
			delete(mine, h)
		}
	}
	return slices.Sorted(maps.Keys(mine)), nil
}

func (r *Registry) indexHashes(name string) ([]string, error) {
	st, err := r.Existing(name)
	if err != nil {
		return nil, err
	}
	rows, err := st.db.Query(`SELECT content_hash FROM documents WHERE content_hash <> ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// ListBranches enumerates the scoped registry's branches with lineage + age +
// last-access + local doc count, sorted by name.
func (r *Registry) ListBranches() ([]BranchInfo, error) {
	if r.scopedRoot == "" {
		return []BranchInfo{}, nil
	}
	entries, err := os.ReadDir(filepath.Join(r.scopedRoot, "indexes"))
	if err != nil {
		return []BranchInfo{}, nil //nolint:nilerr // no indexes yet
	}
	var out []BranchInfo
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		meta, ok := readBranchMeta(r.indexHome(e.Name()))
		if !ok {
			continue
		}
		bi := BranchInfo{Name: e.Name(), Parent: meta.Parent, CreatedAt: meta.CreatedAt, LastAccessedAt: meta.LastAccessedAt}
		if st, err := r.Get(e.Name()); err == nil {
			if s, err := st.IndexStatus(); err == nil {
				bi.Documents = s.Documents // local diffs only
			}
		}
		out = append(out, bi)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Close releases every open index.
func (r *Registry) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	var firstErr error
	for _, s := range r.stores {
		if err := s.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	r.stores = map[string]*Store{}
	return firstErr
}

// DefaultSessionBranchTTL is how long a session branch outlives its last write
// (USER 2026-10-30: kept 7 days after the session's last write, so a later
// session can still search it, then removed).
const DefaultSessionBranchTTL = 7 * 24 * time.Hour

// ReapSessionBranches deletes every session branch ("idx@session") whose last
// write is older than ttl, and returns their names. The last write is the
// newest modification time of the branch's storage files: every write lands
// in the index file or its write-ahead log.
func (r *Registry) ReapSessionBranches(ttl time.Duration, now time.Time) ([]string, error) {
	if ttl <= 0 {
		ttl = DefaultSessionBranchTTL
	}
	branches, err := r.ListBranches()
	if err != nil {
		return nil, err
	}
	var reaped []string
	for _, b := range branches {
		if _, ok := SessionBranchParent(b.Name); !ok {
			continue
		}
		last := lastWrite(r.indexHome(b.Name))
		if last.IsZero() || now.Sub(last) < ttl {
			continue
		}
		if err := r.DeleteBranch(b.Name); err != nil {
			return reaped, err
		}
		reaped = append(reaped, b.Name)
	}
	return reaped, nil
}

// lastWrite is the newest modification time of the files directly in home.
func lastWrite(home Home) time.Time {
	var last time.Time
	ents, err := os.ReadDir(string(home))
	if err != nil {
		return last
	}
	for _, e := range ents {
		if fi, err := e.Info(); err == nil && !e.IsDir() && fi.ModTime().After(last) {
			last = fi.ModTime()
		}
	}
	return last
}
