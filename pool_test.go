package raglit

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/iodesystems/raglit/internal/testlong"
)

func openScopedIndex(t *testing.T, root, name string) *Store {
	t.Helper()
	s, err := OpenHome(Home(filepath.Join(root, "indexes", name)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// TestPool_CrossIndexReuse proves the shared pool eliminates duplicate indexing
// work: index A processes a doc (with embeddings); index B reuses it from the
// pool with NO embedder — yet gets the same fragments AND cached vectors.
func TestPool_CrossIndexReuse(t *testing.T) {
	root := t.TempDir()
	pool, err := OpenPool(root)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	ctx := context.Background()
	const recipe, file = "recipe-v1", "filehash-x"

	// Index A: the expensive path (embed via the fake client).
	a := openScopedIndex(t, root, "a")
	a.SetEmbedder(NewEmbedder(&fakeVecClient{}, "fake"))
	must(t, a.Ingest(ctx, Document{Path: "file:///x.md", Title: "X", Fragments: []Fragment{
		{Page: 1, Ord: 0, Text: "alpha zebra"},
		{Page: 2, Ord: 0, Text: "beta walrus"},
	}}))
	doc, err := a.ExportDoc("file:///x.md")
	must(t, err)
	if len(doc.Fragments) != 2 || len(doc.Fragments[0].Vec) == 0 {
		t.Fatalf("export = %d frags, first vec len %d (want 2 frags with vectors)", len(doc.Fragments), len(doc.Fragments[0].Vec))
	}
	must(t, pool.Put(recipe, file, doc))

	// Index B: reuse from the pool, no embedder configured → no re-embed work.
	b := openScopedIndex(t, root, "b")
	got, ok, err := pool.Get(recipe, file)
	must(t, err)
	if !ok {
		t.Fatal("pool miss after Put")
	}
	n, err := b.IngestPooled(ctx, "file:///x.md", got.Title, got, pool.FileDir(file))
	must(t, err)
	if n != 2 {
		t.Fatalf("IngestPooled indexed %d fragments, want 2", n)
	}
	// B is searchable and carries the cached vectors despite having no embedder.
	if h, _ := b.Search("zebra", 5); len(h) != 1 {
		t.Fatalf("B should find pooled content: %d hits", len(h))
	}
	var vecs int
	if err := b.db.QueryRow(`SELECT COUNT(*) FROM fragment_vectors`).Scan(&vecs); err != nil {
		t.Fatal(err)
	}
	if vecs != 2 {
		t.Fatalf("B vectors reused from pool = %d, want 2 (no re-embed)", vecs)
	}
	// A miss for a different recipe (alt model) — reprocess, not reuse.
	if _, ok, _ := pool.Get("recipe-v2", file); ok {
		t.Fatal("different recipe must be a pool miss")
	}
}

func TestPool_GCEvictsLRU(t *testing.T) {
	// Pool Put/Get/GC over SQLite is slow under parallel landing load
	// even though it is fast idle.
	p := testlong.Declare(t, "pool Put/Get/GC over SQLite under parallel landing load", "phases")
	p.Total(6)

	root := t.TempDir()
	pool, err := OpenPool(root)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	put := func(file string) {
		must(t, pool.Put("recipe", file, PooledDoc{Fragments: []PooledFragment{{Text: file}}}))
	}
	put("f1")
	put("f2")
	put("f3")
	if st, _ := pool.Stats(); st.Entries != 3 {
		t.Fatalf("entries = %d, want 3", st.Entries)
	}
	p.Step(1)
	// Bump f3 and f1 to most-recently-used; f2 is now the LRU.
	pool.Get("recipe", "f3")
	pool.Get("recipe", "f1")
	p.Step(1)

	// Nothing to do when both budgets are disabled.
	if n, _ := pool.GC(GCPolicy{}); n != 0 {
		t.Fatalf("GC(0,0) evicted %d, want 0", n)
	}
	p.Step(1)
	// Cap at 2 → evict the single LRU entry (f2).
	n, err := pool.GC(GCPolicy{MaxEntries: 2})
	must(t, err)
	if n != 1 {
		t.Fatalf("GC evicted %d, want 1", n)
	}
	p.Step(1)
	if _, ok, _ := pool.Get("recipe", "f2"); ok {
		t.Fatal("f2 (LRU) should have been evicted")
	}
	for _, keep := range []string{"f1", "f3"} {
		if _, ok, _ := pool.Get("recipe", keep); !ok {
			t.Fatalf("%s should have survived GC", keep)
		}
	}
	p.Step(1)
	if st, _ := pool.Stats(); st.Entries != 2 {
		t.Fatalf("entries after GC = %d, want 2", st.Entries)
	}
	p.Step(1)
}

func TestPool_GCByteBudget(t *testing.T) {
	root := t.TempDir()
	pool, err := OpenPool(root)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	big := PooledFragment{Text: string(make([]byte, 2000))}
	for _, f := range []string{"f1", "f2", "f3", "f4"} {
		must(t, pool.Put("r", f, PooledDoc{Fragments: []PooledFragment{big}}))
	}
	st, _ := pool.Stats()
	if st.Bytes == 0 {
		t.Fatal("Stats.Bytes should be > 0")
	}
	// Make f3/f4 most-recently-used; f1/f2 are the oldest (evicted first).
	pool.Get("r", "f4")
	pool.Get("r", "f3")

	n, err := pool.GC(GCPolicy{MaxBytes: st.Bytes / 2})
	must(t, err)
	if n == 0 {
		t.Fatal("byte budget should have evicted the oldest entries")
	}
	after, _ := pool.Stats()
	if after.Bytes > st.Bytes/2 {
		t.Fatalf("still over budget: %d > %d", after.Bytes, st.Bytes/2)
	}
	if _, ok, _ := pool.Get("r", "f4"); !ok {
		t.Fatal("f4 (most-recently-used) must survive")
	}
	if _, ok, _ := pool.Get("r", "f1"); ok {
		t.Fatal("f1 (oldest) must be evicted")
	}
}

func TestPool_GCCountsAndFreesImageBytes(t *testing.T) {
	root := t.TempDir()
	pool, err := OpenPool(root)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	// A ~5KB source page image for the entry.
	imgSrc := filepath.Join(t.TempDir(), "p0001.png")
	must(t, os.WriteFile(imgSrc, make([]byte, 5000), 0o644))
	must(t, pool.Put("r", "f1", PooledDoc{
		Fragments: []PooledFragment{{Text: "small"}},
		Pages:     []PooledPage{{Page: 1, Engine: "vision", Image: imgSrc}},
	}))

	// Stats.Bytes must include the copied image (well over the tiny payload).
	st, _ := pool.Stats()
	if st.Bytes < 5000 {
		t.Fatalf("Stats.Bytes=%d should include the ~5KB image", st.Bytes)
	}
	// A byte budget below the image forces eviction (the payload alone is tiny).
	n, err := pool.GC(GCPolicy{MaxBytes: 100})
	must(t, err)
	if n != 1 {
		t.Fatalf("GC evicted %d, want 1 (image bytes counted toward budget)", n)
	}
	if _, err := os.Stat(pool.FileDir("f1")); !os.IsNotExist(err) {
		t.Fatal("pool-pages dir should be removed when the file's last entry is evicted")
	}
	if after, _ := pool.Stats(); after.Bytes != 0 {
		t.Fatalf("after GC Bytes=%d, want 0", after.Bytes)
	}
}

// The pool is the CHEAP reuse path: a pooled document is replayed without OCR or
// segmentation. Anything the fragmenter worked out therefore has to survive the
// round trip, or every reuse silently reintroduces the bug — and because the pool
// is shared across projects, losing it here loses it everywhere.
func TestPooledFragmentKeepsPageBoundaries(t *testing.T) {
	in := PooledDoc{Title: "t", Fragments: []PooledFragment{{
		Page: 3, Ord: 0, Text: "aaa bbb ccc",
		PageSpans: []PageSpan{{Off: 0, Page: 3}, {Off: 4, Page: 4}, {Off: 8, Page: 5}},
	}}}
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var out PooledDoc
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	got := out.Fragments[0].PageSpans
	if len(got) != 3 {
		t.Fatalf("boundaries lost through the pool: %+v", got)
	}
	if got[2] != (PageSpan{Off: 8, Page: 5}) {
		t.Errorf("last boundary wrong: %+v", got[2])
	}
	// A payload pooled before the field existed must read back as nil, not error.
	var legacy PooledDoc
	if err := json.Unmarshal([]byte(`{"title":"t","fragments":[{"page":1,"ord":0,"text":"x"}]}`), &legacy); err != nil {
		t.Fatalf("old pool payloads must still load: %v", err)
	}
	if legacy.Fragments[0].PageSpans != nil {
		t.Error("a pre-field payload should have no boundaries")
	}
}
