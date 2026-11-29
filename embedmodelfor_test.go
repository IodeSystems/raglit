package raglit

import (
	"context"
	"testing"
)

// Config.EmbedModelFor resolves the embed model one index's ingest uses:
// the index's own choice, else the project default, else "".
func TestEmbedModelForPrefersIndexOverProjectDefault(t *testing.T) {
	c := Config{
		EmbedModel: "project-model",
		Indexes: map[string]IndexConfig{
			"records": {EmbedModel: "records-model"},
			"corresp": {},
			"unknown": {},
		},
	}
	if got := c.EmbedModelFor("records"); got != "records-model" {
		t.Errorf("records must get its own model, got %q", got)
	}
	if got := c.EmbedModelFor("corresp"); got != "project-model" {
		t.Errorf("corresp must fall through to the project default, got %q", got)
	}
	if got := c.EmbedModelFor("unknown"); got != "project-model" {
		t.Errorf("unknown index must get the project default, got %q", got)
	}
}

// A project with no embed model: every index gets "" (lexical-only).
func TestEmbedModelForNoProjectDefault(t *testing.T) {
	c := Config{
		Indexes: map[string]IndexConfig{
			"records": {EmbedModel: "some-model"},
			"plain":   {},
		},
	}
	if got := c.EmbedModelFor("records"); got != "some-model" {
		t.Errorf("records must get its own model, got %q", got)
	}
	if got := c.EmbedModelFor("plain"); got != "" {
		t.Errorf("plain must get empty (no project default), got %q", got)
	}
}

// A zero config resolves to "" for every index.
func TestEmbedModelForZeroConfig(t *testing.T) {
	var c Config
	if got := c.EmbedModelFor("anything"); got != "" {
		t.Errorf("zero config must resolve to empty, got %q", got)
	}
}

// setEmbedderFromModels sets the store's embedder from the resolved model in
// Models: a non-empty model creates an embedder for it, an empty model leaves
// the store untouched.
func TestSetEmbedderFromModelsSetsStoreEmbedder(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	// With a model: the store gets an embedder for that model.
	setEmbedderFromModels(s, Models{Embed: ModelRole{Model: "per-index-model"}, Channels: NewChannels()})
	if emb := s.textEmbedder(); emb == nil || emb.Model != "per-index-model" {
		t.Fatalf("store embedder = %v, want model per-index-model", emb)
	}

	// With an empty model: the store's embedder is untouched.
	s.SetEmbedder(NewEmbedder(&fakeVecClient{}, "original"))
	setEmbedderFromModels(s, Models{Embed: ModelRole{Model: ""}, Channels: NewChannels()})
	if emb := s.textEmbedder(); emb == nil || emb.Model != "original" {
		t.Fatalf("empty model must not change the store embedder, got %v", emb)
	}
}

// Composition: an index with embed_model set uses that model for ingest.
// EmbedModelFor resolves to the per-index model, and ingest embeds fragments
// with an embedder for that model.
func TestIngestUsesPerIndexEmbedModel(t *testing.T) {
	home := t.TempDir()
	cfg := Config{
		EmbedModel: "project-emb",
		Indexes: map[string]IndexConfig{
			"records": {EmbedModel: "records-emb"},
		},
	}
	if err := SaveConfig(Home(home), cfg); err != nil {
		t.Fatal(err)
	}

	reg, err := OpenRegistry(Home(home))
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()

	st, err := reg.Get("records")
	if err != nil {
		t.Fatal(err)
	}
	if st.IndexName() != "records" {
		t.Fatalf("IndexName = %q, want records", st.IndexName())
	}

	// Resolve the per-index model the same way buildWorker does.
	cfg2, _, _ := LoadConfig(Home(home))
	model := cfg2.EmbedModelFor(st.IndexName())
	if model != "records-emb" {
		t.Fatalf("EmbedModelFor(records) = %q, want records-emb", model)
	}

	// Set the embedder the way NewWorker does after resolving.
	rec := &recordingVecClient{}
	st.SetEmbedder(NewEmbedder(rec, model))

	// Ingest: fragments must be embedded by the per-index model.
	doc := Document{Path: "test.pdf", Title: "Test", Fragments: []Fragment{{Text: "hello world", Ord: 0}}}
	if err := st.Ingest(context.Background(), doc); err != nil {
		t.Fatal(err)
	}
	embedded := rec.take()
	if len(embedded) == 0 {
		t.Fatal("no fragments were embedded")
	}
}

// Composition: an index without embed_model keeps the project default for ingest.
func TestIngestKeepsProjectDefaultEmbedModel(t *testing.T) {
	home := t.TempDir()
	cfg := Config{
		EmbedModel: "project-emb",
		Indexes: map[string]IndexConfig{
			"plain": {},
		},
	}
	if err := SaveConfig(Home(home), cfg); err != nil {
		t.Fatal(err)
	}

	reg, err := OpenRegistry(Home(home))
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()

	st, err := reg.Get("plain")
	if err != nil {
		t.Fatal(err)
	}

	// Resolve: no per-index model, so the project default applies.
	cfg2, _, _ := LoadConfig(Home(home))
	model := cfg2.EmbedModelFor(st.IndexName())
	if model != "project-emb" {
		t.Fatalf("EmbedModelFor(plain) = %q, want project-emb", model)
	}

	// Set the embedder and ingest.
	rec := &recordingVecClient{}
	st.SetEmbedder(NewEmbedder(rec, model))
	doc := Document{Path: "doc.pdf", Title: "Doc", Fragments: []Fragment{{Text: "some text", Ord: 0}}}
	if err := st.Ingest(context.Background(), doc); err != nil {
		t.Fatal(err)
	}
	if len(rec.take()) == 0 {
		t.Fatal("no fragments were embedded")
	}
}

// searchFactory is the per-index search-embedder factory wired the way the
// daemon does it (llmFlags.searchEmbedderFor): resolve the index's model, build an
// embedder for a non-default model, else return nil so the store falls back to
// the registry's project-default embedder. It records each built embedder's
// client so a test can see which model embedded a query.
func searchFactory(cfg Config) (func(string) *Embedder, map[string]*recordingVecClient) {
	recs := map[string]*recordingVecClient{}
	return func(name string) *Embedder {
		model := cfg.EmbedModelFor(name)
		if model == "" || model == cfg.EmbedModel {
			return nil
		}
		rec := &recordingVecClient{}
		recs[model] = rec
		return NewEmbedder(rec, model)
	}, recs
}

// Composition: an index with embed_model set uses that model for the SEARCH
// query. The registry's per-index factory (SetEmbedderFor) resolves the index's
// model and builds its embedder, getLocked sets it on the store, and VecSearch
// embeds the query with it — not the project default the registry also carries.
func TestSearchUsesPerIndexEmbedModel(t *testing.T) {
	home := t.TempDir()
	cfg := Config{
		EmbedModel: "project-emb",
		Indexes: map[string]IndexConfig{
			"records": {EmbedModel: "records-emb"},
		},
	}
	if err := SaveConfig(Home(home), cfg); err != nil {
		t.Fatal(err)
	}

	reg, err := OpenRegistry(Home(home))
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()

	// The project-default embedder, as the daemon sets it on the registry.
	projectRec := &recordingVecClient{}
	reg.SetEmbedder(NewEmbedder(projectRec, "project-emb"))
	// The per-index factory, as the daemon builds it.
	factory, recs := searchFactory(cfg)
	reg.SetEmbedderFor(factory)

	st, err := reg.Get("records")
	if err != nil {
		t.Fatal(err)
	}
	emb := st.textEmbedder()
	if emb == nil || emb.Model != "records-emb" {
		t.Fatalf("store search embedder = %v, want model records-emb", emb)
	}
	if _, err := st.VecSearch(context.Background(), "walrus hunt", 5); err != nil {
		t.Fatal(err)
	}
	// The query is embedded by the per-index model, not the project default.
	if got := recs["records-emb"].take(); len(got) == 0 {
		t.Fatal("the per-index model embedded no query")
	}
	if got := projectRec.take(); len(got) != 0 {
		t.Fatalf("the project default embedded the query (%q) though the index has its own model", got)
	}
}

// Composition: an index without embed_model keeps the project default for the
// SEARCH query, unchanged from today. The factory resolves to the project
// default and returns nil, so the store takes the registry's default embedder
// and VecSearch embeds the query with it.
func TestSearchKeepsProjectDefaultEmbedModel(t *testing.T) {
	home := t.TempDir()
	cfg := Config{
		EmbedModel: "project-emb",
		Indexes: map[string]IndexConfig{
			"plain": {},
		},
	}
	if err := SaveConfig(Home(home), cfg); err != nil {
		t.Fatal(err)
	}

	reg, err := OpenRegistry(Home(home))
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()

	projectRec := &recordingVecClient{}
	reg.SetEmbedder(NewEmbedder(projectRec, "project-emb"))
	factory, recs := searchFactory(cfg)
	reg.SetEmbedderFor(factory)

	st, err := reg.Get("plain")
	if err != nil {
		t.Fatal(err)
	}
	emb := st.textEmbedder()
	if emb == nil || emb.Model != "project-emb" {
		t.Fatalf("store search embedder = %v, want the project default project-emb", emb)
	}
	if _, err := st.VecSearch(context.Background(), "walrus hunt", 5); err != nil {
		t.Fatal(err)
	}
	if got := projectRec.take(); len(got) == 0 {
		t.Fatal("the project default embedded no query; it should, unchanged from today")
	}
	if len(recs) != 0 {
		t.Fatalf("a per-index model was built for an index that set none: %v", recs)
	}
}
