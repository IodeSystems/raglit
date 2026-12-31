package raglit

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestBranch_OverlayCOWTombstoneAndLifecycle(t *testing.T) {
	root := t.TempDir()
	reg, err := OpenScopedRegistry(root)
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	ctx := context.Background()

	// Parent "main" with two docs (distinctive tokens for FTS isolation).
	main, _ := reg.Get("main")
	must(t, main.Ingest(ctx, Document{Path: "file:///a.md", Title: "A", Fragments: []Fragment{{Text: "apple zebra"}}}))
	must(t, main.Ingest(ctx, Document{Path: "file:///b.md", Title: "B", Fragments: []Fragment{{Text: "banana walrus"}}}))

	// Fork a branch off main.
	if err := reg.ForkBranch("feat", "main"); err != nil {
		t.Fatal(err)
	}
	feat, _ := reg.Get("feat")
	if feat.parent == nil {
		t.Fatal("branch not wired to its parent")
	}

	// A fresh branch overlays the parent: it sees both parent docs.
	if h, _ := feat.Search("zebra", 5); len(h) != 1 {
		t.Fatalf("branch should see parent doc a: %d hits", len(h))
	}
	if docs, _ := feat.Documents(); len(docs) != 2 {
		t.Fatalf("branch should list both parent docs: %d", len(docs))
	}

	// Copy-on-write: modify a.md IN the branch → it shadows the parent's a.md.
	must(t, feat.Ingest(ctx, Document{Path: "file:///a.md", Title: "A2", Fragments: []Fragment{{Text: "apricot phoenix"}}}))
	if h, _ := feat.Search("zebra", 5); len(h) != 0 {
		t.Fatalf("branch a shadows parent a — 'zebra' should be gone: %d", len(h))
	}
	if h, _ := feat.Search("phoenix", 5); len(h) != 1 {
		t.Fatalf("branch a's own content should be searchable: %d", len(h))
	}
	// Parent is untouched (COW).
	if h, _ := main.Search("zebra", 5); len(h) != 1 {
		t.Fatalf("parent must keep its a.md: %d", len(h))
	}
	if h, _ := main.Search("phoenix", 5); len(h) != 0 {
		t.Fatalf("parent must not see branch edits: %d", len(h))
	}
	// get_document overlay resolves the branch's version.
	if c, _ := feat.DocText("file:///a.md", 0, 0, 0); c.Title != "A2" {
		t.Fatalf("DocText should return the branch's a.md (A2), got %q", c.Title)
	}

	// Delete b.md in the branch (tombstone): hidden in branch, present in parent.
	must(t, feat.DeleteDocument("file:///b.md"))
	if h, _ := feat.Search("walrus", 5); len(h) != 0 {
		t.Fatalf("tombstoned b must be hidden in the branch: %d", len(h))
	}
	if h, _ := main.Search("walrus", 5); len(h) != 1 {
		t.Fatalf("parent b must survive the branch tombstone: %d", len(h))
	}
	if _, err := feat.DocText("file:///b.md", 0, 0, 0); err == nil {
		t.Fatal("tombstoned b should be not-found in the branch")
	}
	if docs, _ := feat.Documents(); len(docs) != 1 {
		t.Fatalf("branch should now list only a.md: %d docs", len(docs))
	}

	// list branches: lineage + age + local diff count (a's branch copy = 1).
	brs, err := reg.ListBranches()
	if err != nil {
		t.Fatal(err)
	}
	if len(brs) != 1 || brs[0].Name != "feat" || brs[0].Parent != "main" {
		t.Fatalf("ListBranches = %+v", brs)
	}
	if brs[0].CreatedAt == 0 || brs[0].LastAccessedAt == 0 {
		t.Fatalf("branch age/last-access unset: %+v", brs[0])
	}
	if brs[0].Documents != 1 {
		t.Fatalf("branch local docs = %d, want 1 (only a.md's branch copy)", brs[0].Documents)
	}

	// delete branch: storage removed, parent intact.
	if err := reg.DeleteBranch("feat"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "indexes", "feat")); !os.IsNotExist(err) {
		t.Fatal("branch storage was not removed")
	}
	if h, _ := main.Search("walrus", 5); len(h) != 1 {
		t.Fatal("parent must be intact after branch delete")
	}
	if brs, _ := reg.ListBranches(); len(brs) != 0 {
		t.Fatalf("no branches should remain: %+v", brs)
	}
}

// TestRegistry_ExistingDoesNotResurrectADeletedIndex pins the race that made a
// deleted branch come back.
//
// The worker loops walk reg.Names() and then open each name in turn. Get CREATES
// on demand — which is right for ingest, where POSTing to a new index name
// should make it — so a name deleted between the listing and the open was
// recreated as an empty index. Observed live: a branch deleted through the UI
// answered ok and its index.sqlite was back within the same second, listed
// everywhere and impossible to remove while the daemon ran.
func TestRegistry_ExistingDoesNotResurrectADeletedIndex(t *testing.T) {
	root := t.TempDir()
	reg, err := OpenScopedRegistry(root)
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()

	main, _ := reg.Get("main")
	must(t, main.Ingest(context.Background(), Document{
		Path: "file:///a.md", Title: "A", Fragments: []Fragment{{Text: "apple zebra"}},
	}))
	if err := reg.ForkBranch("feat", "main"); err != nil {
		t.Fatal(err)
	}

	// What a worker pass holds: the names as they were BEFORE the delete.
	names := reg.Names()
	if err := reg.DeleteBranch("feat"); err != nil {
		t.Fatal(err)
	}

	for _, n := range names {
		if _, err := reg.Existing(n); err != nil {
			continue // "feat" — which is the whole point
		}
	}
	if _, err := os.Stat(filepath.Join(root, "indexes", "feat")); err == nil {
		t.Fatal("Existing recreated the deleted branch's storage")
	}
	for _, n := range reg.Names() {
		if n == "feat" {
			t.Fatal("deleted branch is back in the registry listing")
		}
	}

	// The same walk through Get is what the bug WAS — kept so the difference
	// between the two is recorded rather than remembered.
	for _, n := range names {
		if _, err := reg.Get(n); err != nil {
			t.Fatalf("Get(%q): %v", n, err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "indexes", "feat")); err != nil {
		t.Fatal("Get no longer creates on demand — ingest to a new index name depends on that")
	}
}

// Vector and hybrid search overlay branch-over-parent like FTS does: the parent's
// vectors show through, a shadowed parent doc does not, and fragment ids from
// two databases do not merge in the fusion.
func TestBranch_VectorOverlay(t *testing.T) {
	reg, err := OpenScopedRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	reg.SetEmbedder(NewEmbedder(&fakeVecClient{}, "fake"))
	ctx := context.Background()
	main, _ := reg.Get("main")
	must(t, main.Ingest(ctx, Document{Path: "file:///p-auth.md", Title: "P", Fragments: []Fragment{{Text: "parent token refresh"}}}))
	must(t, main.Ingest(ctx, Document{Path: "file:///shadowed.md", Title: "S", Fragments: []Fragment{{Text: "old auth token"}}}))
	must(t, reg.ForkBranch("feat", "main"))
	feat, _ := reg.Get("feat")
	// Same fragment id (1) as the parent's first doc, in a different database.
	must(t, feat.Ingest(ctx, Document{Path: "file:///b-auth.md", Title: "B", Fragments: []Fragment{{Text: "branch auth token"}}}))
	must(t, feat.Ingest(ctx, Document{Path: "file:///shadowed.md", Title: "S2", Fragments: []Fragment{{Text: "deploy rollback"}}}))

	paths := func(hs []Hit) map[string]bool {
		m := map[string]bool{}
		for _, h := range hs {
			m[h.Path] = true
		}
		return m
	}
	vh, err := feat.VecSearch(ctx, "token", 10)
	if err != nil {
		t.Fatal(err)
	}
	if p := paths(vh); !p["file:///p-auth.md"] || !p["file:///b-auth.md"] {
		t.Fatalf("branch vector search should see both layers: %v", p)
	}
	for _, h := range vh {
		if h.Path == "file:///shadowed.md" && h.Text == "old auth token" {
			t.Fatal("shadowed parent doc surfaced through vector search")
		}
	}
	hh, err := feat.HybridSearch(ctx, "token", 10)
	if err != nil {
		t.Fatal(err)
	}
	if p := paths(hh); !p["file:///p-auth.md"] || !p["file:///b-auth.md"] {
		t.Fatalf("hybrid fused two layers' id-1 fragments into one: %v", p)
	}
	if title, pages, err := feat.DocReview("file:///p-auth.md"); err != nil || title != "P" {
		t.Fatalf("DocReview through the branch: title=%q pages=%d err=%v", title, len(pages), err)
	}
	if title, _, _ := feat.DocReview("file:///shadowed.md"); title != "S2" {
		t.Fatalf("DocReview of a shadowed doc = %q, want the branch's", title)
	}
}

// Figures and page images of a parent document show through a branch; the
// own-layer figure search leaves them out.
func TestBranch_FiguresAndPageImagesOverlay(t *testing.T) {
	reg, err := OpenScopedRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	reg.SetEmbedder(NewEmbedder(&fakeVecClient{}, "fake"))
	ctx := context.Background()
	main, _ := reg.Get("main")
	ocr := NewOCR(&okChatter{text: "body text"})
	sg := NewSegmenter(&scriptChatter{replies: []string{
		`{"continues_previous":false,"fragments":[{"text":"intro [FIGURE: an invoice billing summary table] outro"}]}`,
	}})
	units := []ingestUnit{{page: 1, mime: "image/png", data: []byte("img1")}}
	// A real source file: a pipeline-ingested document whose file does not
	// exist is gone, and figure search omits gone documents (prune.go).
	docPath := filepath.Join(t.TempDir(), "doc.pdf")
	must(t, os.WriteFile(docPath, []byte("img1"), 0o644))
	if _, _, err := main.ingestUnits(ctx, sg, ocr, docPath, "Doc", units, FragConfig{}, nil); err != nil {
		t.Fatal(err)
	}
	must(t, reg.ForkBranch("feat", "main"))
	feat, _ := reg.Get("feat")

	if figs, err := feat.SearchFigures(ctx, "billing invoice", 5); err != nil || len(figs) != 1 {
		t.Fatalf("branch figure search: %d figures, err=%v; want the parent's 1", len(figs), err)
	}
	if figs, _ := feat.SearchFiguresOwnLayer(ctx, "billing invoice", "", 5); len(figs) != 0 {
		t.Fatalf("own-layer figure search returned the parent's figures: %d", len(figs))
	}
	want, _ := main.PageImagePath(docPath, 1)
	if want == "" {
		t.Fatal("the parent saved no page image; the image half of this test proves nothing")
	}
	got, err := feat.PageImagePath(docPath, 1)
	if err != nil || got != want {
		t.Fatalf("branch page image = %q (err %v), want the parent's %q", got, err, want)
	}
	if !feat.ServesPageImage(got) {
		t.Fatal("the branch refuses to serve its parent's page image")
	}
	if feat.ServesPageImage("/etc/passwd") {
		t.Fatal("ServesPageImage accepted a host file")
	}
}

func TestBranch_Diff(t *testing.T) {
	reg, err := OpenScopedRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	ctx := context.Background()
	main, _ := reg.Get("main")
	for _, p := range []string{"a", "b", "c"} {
		must(t, main.Ingest(ctx, Document{Path: "file:///" + p + ".md", Title: p, Fragments: []Fragment{{Text: p + " text"}}}))
		must(t, main.SetDocumentHash("file:///"+p+".md", "h-"+p))
	}
	must(t, reg.ForkBranch("feat", "main"))
	feat, _ := reg.Get("feat")
	if d, _ := feat.BranchDiff(); len(d) != 0 {
		t.Fatalf("a fresh branch differs: %+v", d)
	}
	must(t, feat.Ingest(ctx, Document{Path: "file:///a.md", Title: "a2", Fragments: []Fragment{{Text: "new a"}}}))
	must(t, feat.SetDocumentHash("file:///a.md", "h-a2"))
	must(t, feat.Ingest(ctx, Document{Path: "file:///b.md", Title: "b", Fragments: []Fragment{{Text: "b text"}}}))
	must(t, feat.SetDocumentHash("file:///b.md", "h-b"))
	must(t, feat.Ingest(ctx, Document{Path: "file:///n.md", Title: "n", Fragments: []Fragment{{Text: "new"}}}))
	must(t, feat.DeleteDocument("file:///c.md"))
	must(t, feat.DeleteDocument("file:///nowhere.md")) // hides nothing: not reported

	d, err := feat.BranchDiff()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, c := range d {
		got[c.Path] = c.Change
	}
	want := map[string]string{"file:///a.md": "changed", "file:///b.md": "same", "file:///n.md": "added", "file:///c.md": "deleted"}
	if len(got) != len(want) {
		t.Fatalf("diff = %+v, want %v", d, want)
	}
	for p, c := range want {
		if got[p] != c {
			t.Errorf("%s: %q, want %q", p, got[p], c)
		}
	}

	// A branch of a branch diffs against its parent's VIEW: c is gone there.
	must(t, reg.ForkBranch("sub", "feat"))
	sub, _ := reg.Get("sub")
	must(t, sub.Ingest(ctx, Document{Path: "file:///c.md", Title: "c", Fragments: []Fragment{{Text: "c back"}}}))
	if d, _ := sub.BranchDiff(); len(d) != 1 || d[0].Change != "added" {
		t.Fatalf("sub diff = %+v, want c.md added", d)
	}
	if d, _ := main.BranchDiff(); d != nil {
		t.Fatalf("a non-branch has a diff: %+v", d)
	}
}

func TestReadBranch(t *testing.T) {
	plain := Home(t.TempDir())
	if m, ok, err := ReadBranch(plain); ok || err != nil || m != (BranchMeta{}) {
		t.Fatalf("plain home = %+v, %v, %v", m, ok, err)
	}
	want := BranchMeta{Parent: "p", Root: "/w", ParentRoot: "/m", CreatedAt: 1, LastAccessedAt: 2}
	must(t, writeBranchMeta(plain, want))
	if m, ok, err := ReadBranch(plain); !ok || err != nil || m != want {
		t.Fatalf("branch home = %+v, %v, %v", m, ok, err)
	}
	must(t, os.WriteFile(branchMetaPath(plain), []byte("{"), 0o644))
	if _, ok, err := ReadBranch(plain); ok || err == nil {
		t.Fatalf("malformed branch.json: ok=%v err=%v", ok, err)
	}
}
