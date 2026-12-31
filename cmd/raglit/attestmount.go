package main

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"

	"github.com/iodesystems/raglit"
	"github.com/iodesystems/raglit/attest"
	"github.com/iodesystems/raglit/attest/service"
)

// The review workbench, in the daemon, for every index.
//
// It ran as `raglit attest`: one process per document, on an ad-hoc port,
// rooted at whatever directory the named file happened to sit in. That is fine
// for looking at one sheet and useless for validating a corpus — the daemon
// already knows every index and every document, and knew nothing about regions
// or verdicts, while the review server knew regions and exactly one directory.
//
// attest was built to be mounted: "A host with its own router, its own auth and
// its own middleware calls Register once and gets the review API inside its API
// — same OpenAPI document, same auth, one deployment." Nobody had called it.
// This is that call.
//
// One Service PER INDEX rather than one for the daemon. Service.Root is the
// security boundary — "a request cannot reach outside it" — so a single mount
// spanning every corpus would make one root out of unrelated trees, and a bug in
// asset resolution would cross between a legal corpus and a source checkout. Per
// index, the blast radius is the index.

// mountAttest registers the review API and UI for each index that has one.
//
// Errors on an individual index are returned rather than swallowed: a mount that
// silently skips an index looks identical to an index with nothing to review,
// and the whole point of this surface is to say how much has been checked.
func mountAttest(router chi.Router, api huma.API, reg *raglit.Registry) error {
	mounted := map[string]bool{}
	for _, name := range reg.Names() {
		st, err := reg.Get(name)
		if err != nil {
			return fmt.Errorf("attest mount %s: %w", name, err)
		}
		root, err := indexRoot(st)
		if err != nil {
			return fmt.Errorf("attest mount %s: %w", name, err)
		}
		sroot, err := storageRoot(st)
		if err != nil {
			return fmt.Errorf("attest mount %s: %w", name, err)
		}
		if root == "" && sroot == "" {
			// An empty index has no tree to bound a review to. Skipped rather
			// than rooted at "/" — a root nobody chose is the one that lets a
			// path bug reach the whole filesystem.
			continue
		}
		prefix := "/api/attest/" + name
		if root != "" {
			svc := newAttestService(reg, name, st, root)
			if err := svc.Register(api, prefix); err != nil {
				return fmt.Errorf("attest mount %s: %w", name, err)
			}
			// The UI is a plain handler and takes its bases as arguments, so the
			// index lives in the PATH rather than in a query parameter. Every fetch
			// the page makes is relative to the base it was handed, which is what
			// lets one embedded page serve every index unchanged.
			router.Method(http.MethodGet, "/attest/"+name, svc.UI(prefix, prefix+"/source"))
			router.Method(http.MethodGet, prefix+"/source", svc.AssetBytes())
			router.Method(http.MethodHead, prefix+"/source", svc.AssetBytes())
		}
		if sroot != "" {
			// Second, per-index Service rooted at the index storage home.
			// Storage documents (attachments, uploads) live there, not under
			// the corpus root, so the corpus Service's Root boundary stays
			// exactly as it was and storage assets are addressed relative to
			// the home under a distinct prefix.
			svc := newStorageAttestService(reg, name, st, sroot)
			sprefix := prefix + "/storage"
			if err := svc.Register(api, sprefix); err != nil {
				return fmt.Errorf("attest mount %s storage: %w", name, err)
			}
			router.Method(http.MethodGet, "/attest/"+name+"/storage", svc.UI(sprefix, sprefix+"/source"))
			router.Method(http.MethodGet, sprefix+"/source", svc.AssetBytes())
			router.Method(http.MethodHead, sprefix+"/source", svc.AssetBytes())
		}
		mounted[name] = true
	}
	// Indexes that appear after start — a layer registered, an upload into a
	// new name, an empty index that gained documents — have no routes above.
	// chi tries those static routes first; everything else under these
	// prefixes reaches the lazy mounts.
	lazy := &lazyAttest{reg: reg, mounts: map[string]*lazyMount{}}
	router.Handle("/api/attest/{index}/*", lazy)
	router.Method(http.MethodGet, "/attest/{index}", lazy)
	router.Method(http.MethodGet, "/attest/{index}/storage", lazy)
	return nil
}

// newAttestService is one index's review service.
func newAttestService(reg *raglit.Registry, name string, st *raglit.Store, root string) *service.Service {
	return &service.Service{
		Root: root, Ident: indexIdentity(reg, name), Ev: multiEvidence{root: root},
		// Keep the index's projection current as rulings are made, rather
		// than only when somebody remembers to sweep. The log is still the
		// record; this is the queryable view catching up immediately.
		OnWrite: projectVerdicts(st, root),
		// The index already knows every document; walking the root to find
		// them again is what made the review list take minutes.
		Candidates: func(context.Context) ([]string, error) { return st.DocumentPaths() },
	}
}

// newStorageAttestService is one index's review service for storage documents,
// rooted at the index storage home (storageRoot). It is a second Service, not
// a wider corpus one: Root is the security boundary, and the home is an
// unrelated tree from the corpus root. Candidates are only this index's
// storage-origin documents, re-rooted through StoragePath so a copied home
// still resolves. OnWrite projects a storage verdict onto the index rows
// the coverage count reads — see projectStorageVerdicts.
func newStorageAttestService(reg *raglit.Registry, name string, st *raglit.Store, root string) *service.Service {
	return &service.Service{
		Root: root, Ident: indexIdentity(reg, name), Ev: multiEvidence{root: root},
		OnWrite: projectStorageVerdicts(st, root),
		Candidates: func(context.Context) ([]string, error) {
			paths, err := st.DocumentPaths()
			if err != nil {
				return nil, err
			}
			var out []string
			for _, p := range paths {
				if _, ok := storageRel(st, p); !ok {
					continue
				}
				if actual, ok := st.StoragePath(p); ok {
					out = append(out, actual)
				} else {
					// storageRel accepted the entry, so its absolute form
					// is the asset — never hand the Service a file:// URL.
					out = append(out, strings.TrimPrefix(p, "file://"))
				}
			}
			return out, nil
		},
	}
}

// lazyAttest mounts the review surface for an index on first use, on its own
// router. Those operations are absent from /openapi.json — the document is
// built once, at start — but they are the same handlers at the same paths.
type lazyAttest struct {
	reg    *raglit.Registry
	mu     sync.Mutex
	mounts map[string]*lazyMount
}

type lazyMount struct {
	// key is corpus root + "\x00" + storage root; a mount is rebuilt when
	// either widens, so new documents are not hidden behind a stale root.
	key string
	h   http.Handler
}

func (l *lazyAttest) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "index")
	// Read access first, every time: an index can be deleted or made private
	// after its mount was built.
	st, err := l.reg.Read(r.Context(), name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	root, err := indexRoot(st)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	sroot, err := storageRoot(st)
	if err != nil || (root == "" && sroot == "") {
		http.NotFound(w, r)
		return
	}
	key := root + "\x00" + sroot
	l.mu.Lock()
	m := l.mounts[name]
	// The root widens as documents arrive; a mount bounded by the old one
	// would hide the new documents, so it is rebuilt.
	if m == nil || m.key != key {
		sub := chi.NewRouter()
		api := humachi.New(sub, huma.DefaultConfig("raglit attest "+name, version))
		prefix := "/api/attest/" + name
		if root != "" {
			svc := newAttestService(l.reg, name, st, root)
			if err := svc.Register(api, prefix); err != nil {
				l.mu.Unlock()
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			sub.Method(http.MethodGet, "/attest/"+name, svc.UI(prefix, prefix+"/source"))
			sub.Method(http.MethodGet, prefix+"/source", svc.AssetBytes())
			sub.Method(http.MethodHead, prefix+"/source", svc.AssetBytes())
		}
		if sroot != "" {
			svc := newStorageAttestService(l.reg, name, st, sroot)
			sprefix := prefix + "/storage"
			if err := svc.Register(api, sprefix); err != nil {
				l.mu.Unlock()
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			sub.Method(http.MethodGet, "/attest/"+name+"/storage", svc.UI(sprefix, sprefix+"/source"))
			sub.Method(http.MethodGet, sprefix+"/source", svc.AssetBytes())
			sub.Method(http.MethodHead, sprefix+"/source", svc.AssetBytes())
		}
		m = &lazyMount{key: key, h: sub}
		l.mounts[name] = m
	}
	l.mu.Unlock()
	m.h.ServeHTTP(w, r)
}

// commonDir returns the deepest directory that is a prefix of both.
func commonDir(a, b string) string {
	as, bs := strings.Split(filepath.Clean(a), string(filepath.Separator)), strings.Split(filepath.Clean(b), string(filepath.Separator))
	n := min(len(as), len(bs))
	i := 0
	for i < n && as[i] == bs[i] {
		i++
	}
	if i == 0 {
		return string(filepath.Separator)
	}
	return strings.Join(as[:i], string(filepath.Separator))
}

// multiEvidence routes a unit to the renderer for whatever the asset IS.
//
// One Service per index serves audio, text and sheets together, so the renderer
// cannot be chosen when the mount is built — it is a property of each asset. The
// dispatch is on the asset path, which is what the reading already recorded.
type multiEvidence struct{ root string }

func (m multiEvidence) Render(ctx context.Context, a attest.Asset, u attest.Unit) (attest.Artifact, error) {
	ev := evidenceFor(a.ID, m.root)
	if ev == nil {
		// Audio on a box with no ffmpeg. attest turns this into the 501 that
		// says the mount cannot render, which is the honest answer.
		return attest.Artifact{}, fmt.Errorf("raglit: this mount cannot render %s", a.ID)
	}
	return ev.Render(ctx, a, u)
}

// AsSeen and Humane are forwarded only when the chosen renderer implements them.
// Advertising a rendering a renderer does not have would make attest promise a
// reviewer something it then cannot produce.
func (m multiEvidence) AsSeen(ctx context.Context, a attest.Asset, u attest.Unit) (attest.Artifact, error) {
	if ev, ok := evidenceFor(a.ID, m.root).(attest.AsSeenEvidence); ok {
		return ev.AsSeen(ctx, a, u)
	}
	return attest.Artifact{}, fmt.Errorf("raglit: no as-seen rendering for %s", a.ID)
}

func (m multiEvidence) Humane(ctx context.Context, a attest.Asset, u attest.Unit) (attest.Artifact, error) {
	if ev, ok := evidenceFor(a.ID, m.root).(attest.HumaneEvidence); ok {
		return ev.Humane(ctx, a, u)
	}
	return attest.Artifact{}, fmt.Errorf("raglit: no humane rendering for %s", a.ID)
}

// sweepIndex writes a reading for every document in an index that can have one,
// and projects each asset's verdict log into the index.
//
// The reason this exists: attest lists ASSETS WITH A READING, so a corpus where
// nothing has been read looks empty rather than unreviewed. A sweep is what
// turns 406 indexed documents into 406 reviewable ones.
//
// Skips rather than fails, per document. A corpus contains things nothing can
// read — a spreadsheet, a zip, a PDF nobody has run regions over — and one of
// them must not abort a pass over the other four hundred. What was skipped is
// counted and returned, because a sweep that quietly covers half a corpus and
// reports success is the same failure as a review that claims coverage it does
// not have.
type sweepResult struct {
	Wrote   int               `json:"wrote"`
	Skipped int               `json:"skipped"`
	Reasons map[string]string `json:"reasons,omitempty"`
}

func sweepIndex(st *raglit.Store, root string) (sweepResult, error) {
	res := sweepResult{Reasons: map[string]string{}}
	docs, err := st.Documents()
	if err != nil {
		return res, err
	}
	for _, d := range docs {
		if !filepath.IsAbs(d.Path) || attest.IsReading(d.Path) || attest.IsLog(d.Path) ||
			raglit.IsTranscription(d.Path) {
			continue
		}
		rd, _, err := readingFor(d.Path)
		if err != nil {
			res.Skipped++
			res.Reasons[filepath.Base(d.Path)] = err.Error()
			continue
		}
		if _, err := attest.WriteReading(d.Path, rd); err != nil {
			res.Skipped++
			res.Reasons[filepath.Base(d.Path)] = err.Error()
			continue
		}
		res.Wrote++

		// Project whatever rulings already exist beside the asset. A sweep is
		// also how a machine that has never seen these logs catches up on them:
		// the jsonl travels with the corpus, the table does not.
		if log, err := attest.ReadLog(d.Path); err == nil && len(log) > 0 {
			rel, rerr := filepath.Rel(root, d.Path)
			if rerr != nil {
				rel = filepath.Base(d.Path)
			}
			if err := st.PutAttestations(rel, log); err != nil {
				res.Reasons[filepath.Base(d.Path)] = "reading written, verdicts not projected: " + err.Error()
			}
		}
	}
	return res, nil
}

type attestSweepIn struct {
	Project string `query:"project" doc:"project directory; when given, the index is namespaced from its config"`
	Index   string `query:"index" doc:"index to sweep; required"`
}

type attestSweepOut struct{ Body sweepResult }

// attestSweepOp writes readings across an index so its documents can be reviewed.
func attestWriteReadingsOp(reg *raglit.Registry) func(context.Context, *attestSweepIn) (*attestSweepOut, error) {
	return func(ctx context.Context, in *attestSweepIn) (*attestSweepOut, error) {
		index, err := resolveIndexFromProject(ctx, reg, in.Index, in.Project)
		if err != nil {
			return nil, err
		}
		if index == "" {
			return nil, huma.Error400BadRequest("index is required")
		}
		st, err := writeIdx(ctx, reg, index)
		if err != nil {
			return nil, err
		}
		root, err := indexRoot(st)
		if err != nil {
			return nil, huma.Error500InternalServerError("index root", err)
		}
		res, err := sweepIndex(st, root)
		if err != nil {
			return nil, huma.Error500InternalServerError("sweep", err)
		}
		return &attestSweepOut{Body: res}, nil
	}
}

// projectVerdicts re-projects one asset's log into the index after a ruling.
//
// Re-projects the WHOLE log rather than appending the new entry, for the same
// reason PutAttestations does: the log is authoritative and re-reading it is
// idempotent, while tracking what has already been inserted is a second source
// of truth that can drift from the first.
func projectVerdicts(st *raglit.Store, root string) func(string) error {
	return func(assetPath string) error {
		log, err := attest.ReadLog(assetPath)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, assetPath)
		if err != nil {
			rel = filepath.Base(assetPath)
		}
		return st.PutAttestations(rel, log)
	}
}

// projectStorageVerdicts re-projects one storage asset's log into the index
// after a ruling, keyed so the F25 coverage count sees it.
//
// projectVerdicts keys by Rel(corpusRoot, assetPath), which for a storage
// asset is a ".."-climbing path, and Rel(storageHome, assetPath) — the
// storage asset's own spelling — matches neither reader of the projection.
// The coverage query (storecoverage.go) joins attestations.doc on
// documents.path, the indexed spelling: the absolute path for an attachment
// and the file:// URL for an upload, so the asset's on-disk path is not
// always the key. The display spelling, "@"+StorageRel, is the other
// spelling a reader uses for the same document (docView.rel). Project under
// both, so a verdict is recorded once in the log and visible under either
// spelling; CoverageFor counts documents, not projection keys, so the
// second key does not double-count it.
func projectStorageVerdicts(st *raglit.Store, root string) func(string) error {
	return func(assetPath string) error {
		log, err := attest.ReadLog(assetPath)
		if err != nil {
			return err
		}
		var keys []string
		add := func(k string) {
			if k != "" && !slices.Contains(keys, k) {
				keys = append(keys, k)
			}
		}
		if p, ok := indexedStoragePath(st, assetPath); ok {
			add(p)
		}
		if rel, ok := storageRel(st, assetPath); ok {
			add(storagePrefix + filepath.ToSlash(rel))
		}
		if len(keys) == 0 {
			rel, rerr := filepath.Rel(root, assetPath)
			if rerr != nil {
				rel = filepath.Base(assetPath)
			}
			add(rel)
		}
		for _, k := range keys {
			if err := st.PutAttestations(k, log); err != nil {
				return err
			}
		}
		return nil
	}
}

// indexedStoragePath returns the indexed spelling (documents.path) of the
// storage document whose bytes are assetPath, resolving a copied storage
// home and file:// upload identities through StoragePath.
func indexedStoragePath(st *raglit.Store, assetPath string) (string, bool) {
	paths, err := st.DocumentPaths()
	if err != nil {
		return "", false
	}
	for _, p := range paths {
		if strings.TrimPrefix(p, "file://") == assetPath {
			return p, true
		}
		if actual, ok := st.StoragePath(p); ok && actual == assetPath {
			return p, true
		}
	}
	return "", false
}

// indexIdentity is attest's view of the daemon's auth for one index. Auth off →
// Guest, today's behavior. Auth on → the OIDC principal, reading by the index's
// read rule and every ruling by its owner only.
func indexIdentity(reg *raglit.Registry, name string) attest.Identity {
	if !reg.ACLEnabled() {
		return attest.Guest{}
	}
	return aclIdentity{reg: reg, name: name}
}

type aclIdentity struct {
	reg  *raglit.Registry
	name string
}

func (a aclIdentity) Principal(ctx context.Context) (string, error) {
	if p := raglit.PrincipalFrom(ctx); p != "" {
		return p, nil
	}
	return "", fmt.Errorf("no authenticated principal")
}

func (a aclIdentity) Can(ctx context.Context, _ string, p attest.Permission) (bool, error) {
	if !a.reg.CanRead(ctx, a.name) {
		return false, nil
	}
	if p == attest.PermRead {
		return true, nil
	}
	return a.reg.ACLOf(a.name).Owner == raglit.PrincipalFrom(ctx), nil
}
