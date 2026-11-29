package main

import (
	"context"
	"strings"
	"testing"
	"time"

	raglit "github.com/iodesystems/raglit"
)

// modelClient is a VectorClient that returns dim-dimensional vectors.
type modelClient struct{ dim int }

func (c *modelClient) Embed(_ context.Context, _ string, input []string) ([][]float32, error) {
	out := make([][]float32, len(input))
	for i, text := range input {
		v := make([]float32, c.dim)
		if c.dim > 0 {
			v[c.dim-1] = 1
		}
		if strings.Contains(text, "token") {
			v[0] = 1
		}
		out[i] = v
	}
	return out, nil
}

// TestReEmbedOnlyChangedIndex is the F71 composition test: given two indexes,
// one whose per-index embed_model is changed in config, re-embed re-embeds
// only the changed index's fragments with the new model; the other index's
// fragments are untouched.
//
// It composes: Config.EmbedModelFor (per-index resolution), reembedBackfill's
// per-index resolver (which sets each store's embedder before the backfill),
// and Store.SyncEmbedModel (which drops vectors when the model id changes)
// into the promise that changing one index's embed_model re-embeds only that
// index and leaves the other alone.
//
// Positive case: idx_b's model changes → its vectors are dropped and rebuilt
// by the new model. Absence case: idx_a's model is unchanged → its vectors are
// NOT dropped and remain searchable.
func TestReEmbedOnlyChangedIndex(t *testing.T) {
	reg, err := raglit.OpenScopedRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	// Both indexes start with model-a (dim 3).
	embA := raglit.NewEmbedder(&modelClient{dim: 3}, "model-a")
	reg.SetEmbedder(embA)

	const frags = 2
	for _, name := range []string{"idx_a", "idx_b"} {
		s, err := reg.Get(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Ingest(context.Background(), raglit.Document{
			Path:      name + ".md",
			Title:     name,
			Fragments: []raglit.Fragment{{Text: "token refresh"}, {Text: "deploy rollback"}},
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Phase 1: re-embed with both indexes on model-a. This stamps the model
	// and confirms the backfill path works with a per-index resolver.
	resolver1 := map[string]*raglit.Embedder{"idx_a": embA, "idx_b": embA}
	ctx1, cancel1 := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel1()
	q1 := reembedBackfill(ctx1, reg, func(name string) *raglit.Embedder {
		return resolver1[name]
	})
	if q1 == nil {
		t.Fatal("phase 1: reembedBackfill returned nil")
	}
	waitBackfill(t, reg, "idx_a", "idx_b")

	sA, _ := reg.Get("idx_a")
	sB, _ := reg.Get("idx_b")
	if m := sA.EmbedModel(); m != "model-a" {
		t.Fatalf("phase 1: idx_a model = %q, want model-a", m)
	}
	if m := sB.EmbedModel(); m != "model-a" {
		t.Fatalf("phase 1: idx_b model = %q, want model-a", m)
	}
	if miss, _ := sA.MissingVectors(); miss != 0 {
		t.Fatalf("phase 1: idx_a missing vectors = %d, want 0", miss)
	}
	if miss, _ := sB.MissingVectors(); miss != 0 {
		t.Fatalf("phase 1: idx_b missing vectors = %d, want 0", miss)
	}

	// Phase 2: change idx_b's embed model to model-b (dim 5). idx_a stays on
	// model-a. The resolver now returns a DIFFERENT embedder for idx_b.
	embB := raglit.NewEmbedder(&modelClient{dim: 5}, "model-b")
	resolver2 := map[string]*raglit.Embedder{"idx_a": embA, "idx_b": embB}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel2()
	q2 := reembedBackfill(ctx2, reg, func(name string) *raglit.Embedder {
		return resolver2[name]
	})
	if q2 == nil {
		t.Fatal("phase 2: reembedBackfill returned nil")
	}
	waitBackfill(t, reg, "idx_a", "idx_b")

	// Positive: idx_b was re-embedded by model-b.
	if m := sB.EmbedModel(); m != "model-b" {
		t.Fatalf("idx_b model = %q, want model-b (re-embedded by the new model)", m)
	}
	if miss, _ := sB.MissingVectors(); miss != 0 {
		t.Fatalf("idx_b missing vectors = %d, want 0 (fully re-embedded)", miss)
	}

	// Absence: idx_a was NOT touched — its model is unchanged and its vectors
	// are intact (not dropped, not re-embedded by the wrong model).
	if m := sA.EmbedModel(); m != "model-a" {
		t.Fatalf("idx_a model = %q, want model-a (untouched)", m)
	}
	if miss, _ := sA.MissingVectors(); miss != 0 {
		t.Fatalf("idx_a missing vectors = %d, want 0 (untouched)", miss)
	}
}

// waitBackfill polls until all named indexes have 0 missing vectors, or the
// context deadline passes.
func waitBackfill(t *testing.T, reg *raglit.Registry, names ...string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		all := true
		for _, n := range names {
			s, err := reg.Get(n)
			if err != nil {
				t.Fatal(err)
			}
			miss, _ := s.MissingVectors()
			if miss != 0 {
				all = false
				break
			}
		}
		if all {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, n := range names {
		s, _ := reg.Get(n)
		miss, _ := s.MissingVectors()
		t.Fatalf("timed out waiting for %s: %d vectors still missing", n, miss)
	}
}
