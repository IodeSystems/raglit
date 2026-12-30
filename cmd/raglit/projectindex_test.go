package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/danielgtaylor/huma/v2"

	"github.com/iodesystems/raglit"
)

// TestResolveIndexFromProjectNamespacing is the composition proof for the
// project= honor path: a project directory's config namespace plus nsIndex
// yields P__I, already-namespaced CLI names pass through untouched, no
// project leaves the index alone, and an unresolvable project is a 400
// rather than a fall-through to the plain index.
func TestResolveIndexFromProjectNamespacing(t *testing.T) {
	writeProject := func(t *testing.T) string {
		t.Helper()
		home := filepath.Join(t.TempDir(), raglit.ProjectHomeName)
		if err := os.MkdirAll(home, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"project": "MyProj"}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return filepath.Dir(home)
	}
	proj := writeProject(t)

	// Positive: local index namespaced from the project dir's config.
	for _, tc := range []struct{ index, want string }{
		{"default", "myproj__default"},
		{"code", "myproj__code"},
		{"", "myproj__default"},
		// Already namespaced (CLI form): idempotent, never double-prefixed.
		{"myproj__default", "myproj__default"},
		{"myproj__code", "myproj__code"},
	} {
		got, err := resolveIndexFromProject(context.Background(), nil, tc.index, proj)
		if err != nil {
			t.Fatalf("index %q: unexpected error: %v", tc.index, err)
		}
		if got != tc.want {
			t.Errorf("index %q: got %q, want %q", tc.index, got, tc.want)
		}
	}
	// The .raglit home itself is accepted as the project value too.
	if got, err := resolveIndexFromProject(context.Background(), nil, "default", filepath.Join(proj, raglit.ProjectHomeName)); err != nil || got != "myproj__default" {
		t.Errorf("home form: got %q, err %v; want myproj__default", got, err)
	}

	// Absence: no project parameter leaves the index byte-for-byte alone.
	for _, index := range []string{"default", "code", ""} {
		got, err := resolveIndexFromProject(context.Background(), nil, index, "")
		if err != nil || got != index {
			t.Errorf("no project, index %q: got %q, err %v", index, got, err)
		}
	}

	// Unresolvable projects are 400s, not the plain index.
	bad := map[string]string{
		"nonexistent dir": filepath.Join(t.TempDir(), "no-such-project"),
	}
	// A directory with no .raglit/config.json at all.
	empty := t.TempDir()
	if err := os.MkdirAll(filepath.Join(empty, ".raglit"), 0o755); err != nil {
		t.Fatal(err)
	}
	bad["empty .raglit"] = empty
	// A config with no project field.
	noProject := filepath.Join(t.TempDir(), "np")
	if err := os.MkdirAll(filepath.Join(noProject, ".raglit"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(noProject, ".raglit", "config.json"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bad["config without project"] = noProject
	// The reserved "root" namespace.
	rootProj := filepath.Join(t.TempDir(), "rootp")
	if err := os.MkdirAll(filepath.Join(rootProj, ".raglit"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rootProj, ".raglit", "config.json"), []byte(`{"project": "root"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bad["reserved root"] = rootProj

	for name, dir := range bad {
		got, err := resolveIndexFromProject(context.Background(), nil, "default", dir)
		if err == nil {
			t.Errorf("%s: got %q, want 400 error", name, got)
			continue
		}
		var model *huma.ErrorModel
		if !errors.As(err, &model) || model.Status != http.StatusBadRequest {
			t.Errorf("%s: error %v is not a huma 400", name, err)
		}
	}
}
