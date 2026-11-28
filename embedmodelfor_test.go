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
