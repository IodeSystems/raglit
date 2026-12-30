package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/iodesystems/raglit"
)

// resolveIndexFromProject honors a project= query parameter on an
// index-taking endpoint: it resolves the project directory to its namespace
// and applies nsIndex — the same namespacing the CLI applies when it builds
// a daemon index name — so the endpoint answers about P__I, not the plain I.
//
// project carries a project directory (the .raglit ancestor the CLI sends),
// not a namespace name: the namespace is the Project field of the
// <dir>/.raglit/config.json under it. Resolution mirrors resolveProject —
// NormalizeIndexName, with "root" reserved — so a name the CLI would refuse
// is refused here too.
//
// Idempotent: an index already beginning with "<ns>__" is returned
// unchanged, so a CLI call that already namespaced its index is a
// byte-for-byte no-op and is never double-prefixed.
//
// project == "" returns index unchanged. A project that cannot be resolved
// to a namespace — no config, no Project in it, an unreadable or malformed
// config, or the reserved "root" — is a 400, never a silent fall-through to
// the plain index.
//
// ctx and reg are part of the handler-facing signature (mirroring
// readIdx/writeIdx); resolution today is purely on-disk, so neither is used.
func resolveIndexFromProject(ctx context.Context, reg *raglit.Registry, index, project string) (string, error) {
	_ = ctx
	_ = reg
	project = strings.TrimSpace(project)
	if project == "" {
		return index, nil
	}
	ns, err := projectNamespace(project)
	if err != nil {
		return "", huma.Error400BadRequest(err.Error())
	}
	if strings.HasPrefix(strings.TrimSpace(index), ns+nsSep) {
		return index, nil
	}
	return nsIndex(ns, index), nil
}

// projectNamespace resolves a project directory to its normalized namespace.
// The directory may be the project itself (holding .raglit/config.json) or
// the .raglit home itself (holding config.json directly).
func projectNamespace(project string) (string, error) {
	home, ok := projectHome(project)
	if !ok {
		return "", fmt.Errorf("project %q does not resolve to a namespace: no .raglit/config.json under it", project)
	}
	cfg, exists, err := raglit.LoadConfig(home)
	if err != nil {
		return "", fmt.Errorf("project %q: read config: %w", project, err)
	}
	if !exists {
		return "", fmt.Errorf("project %q does not resolve to a namespace: no config.json", project)
	}
	if strings.TrimSpace(cfg.Project) == "" {
		return "", fmt.Errorf("project %q does not resolve to a namespace: config has no \"project\"", project)
	}
	ns := raglit.NormalizeIndexName(cfg.Project)
	if ns == raglit.RootProject {
		return "", fmt.Errorf("project %q: project name %q is reserved: it means the indexes with no project", project, ns)
	}
	return ns, nil
}

// projectHome returns the .raglit home for a project directory, or the
// directory itself when it already is a home. ok is false when neither
// holds a config.json.
func projectHome(project string) (raglit.Home, bool) {
	for _, cand := range []string{filepath.Join(project, raglit.ProjectHomeName), project} {
		if fi, err := os.Stat(filepath.Join(cand, "config.json")); err == nil && !fi.IsDir() {
			return raglit.Home(cand), true
		}
	}
	return "", false
}
