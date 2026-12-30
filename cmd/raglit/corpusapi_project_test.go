package main

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/danielgtaylor/huma/v2"

	"github.com/iodesystems/raglit"
)

// corpusAPIProjectRegistry returns a fresh registry whose namespaced and
// plain default indexes carry different hints, so a handler answering about
// the wrong one is visible.
func corpusAPIProjectRegistry(t *testing.T) *raglit.Registry {
	t.Helper()
	reg, err := raglit.OpenScopedRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reg.Close() })
	return reg
}

func corpusSetHint(t *testing.T, reg *raglit.Registry, index, project, hint string) {
	t.Helper()
	var in putHintIn
	in.Index, in.Project, in.Body.Hint = index, project, hint
	out, err := putIndexHintOp(reg)(context.Background(), &in)
	if err != nil {
		t.Fatal(err)
	}
	if out.Body.Hint != hint {
		t.Fatalf("put hint %q on %q (project %q): got %q", hint, index, project, out.Body.Hint)
	}
}

func corpusGetHint(t *testing.T, reg *raglit.Registry, index, project string) string {
	t.Helper()
	var in indexOnlyIn
	in.Index, in.Project = index, project
	out, err := getIndexHintOp(reg)(context.Background(), &in)
	if err != nil {
		t.Fatal(err)
	}
	return out.Body.Hint
}

func TestCorpusAPIHonorsProject(t *testing.T) {
	reg := corpusAPIProjectRegistry(t)
	proj := projectFixtureDir(t, "MyProj")
	ctx := context.Background()

	// Seed the plain index first, so a namespaced write overwriting it is
	// visible rather than masked by a missing index.
	corpusSetHint(t, reg, "default", "", "plain-hint")
	// Write through project= lands in the namespaced index.
	corpusSetHint(t, reg, "default", proj, "namespaced-hint")
	// Read through project= answers about the namespaced index.
	if got := corpusGetHint(t, reg, "default", proj); got != "namespaced-hint" {
		t.Errorf("get hint with project: got %q, want namespaced-hint", got)
	}
	// The plain index was not touched by the namespaced write.
	if got := corpusGetHint(t, reg, "default", ""); got != "plain-hint" {
		t.Errorf("plain hint after namespaced write: got %q, want plain-hint", got)
	}
	// Already-namespaced CLI form is a no-op, never double-prefixed.
	if got := corpusGetHint(t, reg, "myproj__default", proj); got != "namespaced-hint" {
		t.Errorf("get hint already-namespaced: got %q, want namespaced-hint", got)
	}
	// An unresolvable project is a 400, not a fall-through to the plain index.
	bad := indexOnlyIn{Index: "default", Project: filepath.Join(t.TempDir(), "no-such-project")}
	if _, err := getIndexHintOp(reg)(ctx, &bad); err == nil {
		t.Error("unresolvable project: want error, got nil")
	} else {
		var model *huma.ErrorModel
		if !errors.As(err, &model) || model.Status != http.StatusBadRequest {
			t.Errorf("unresolvable project: error %v is not a huma 400", err)
		}
	}
}

func TestCorpusAPINoProjectUnchanged(t *testing.T) {
	reg := corpusAPIProjectRegistry(t)
	proj := projectFixtureDir(t, "MyProj")

	// Seed distinguishing hints in both indexes.
	corpusSetHint(t, reg, "default", proj, "namespaced-hint")
	corpusSetHint(t, reg, "default", "", "plain-hint")

	// Without project=, the named index answers exactly as named.
	if got := corpusGetHint(t, reg, "default", ""); got != "plain-hint" {
		t.Errorf("no-project get default: got %q, want plain-hint", got)
	}
	if got := corpusGetHint(t, reg, "myproj__default", ""); got != "namespaced-hint" {
		t.Errorf("no-project get myproj__default: got %q, want namespaced-hint", got)
	}

	// A no-project write touches only the plain index.
	corpusSetHint(t, reg, "default", "", "plain-hint-2")
	if got := corpusGetHint(t, reg, "myproj__default", ""); got != "namespaced-hint" {
		t.Errorf("namespaced hint after no-project write: got %q, want namespaced-hint", got)
	}
}
