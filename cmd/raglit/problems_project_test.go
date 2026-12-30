package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"

	"github.com/iodesystems/raglit"
)

// projectFixtureDir writes a project directory whose .raglit/config.json
// names the project, so resolveIndexFromProject can namespace from it.
func projectFixtureDir(t *testing.T, project string) string {
	t.Helper()
	dir := t.TempDir()
	home := filepath.Join(dir, raglit.ProjectHomeName)
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.json"),
		[]byte(`{"project": "`+project+`"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// twoIndexes returns a registry with a withdrawal in the namespaced index
// myproj__default and a different one in the plain default index, so a
// handler answering about the wrong one is visible.
func twoIndexes(t *testing.T) *raglit.Registry {
	t.Helper()
	reg, err := raglit.OpenScopedRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reg.Close() })
	ns, err := reg.Get("myproj__default")
	if err != nil {
		t.Fatal(err)
	}
	if err := ns.Withdraw(raglit.Withdrawal{Path: "/ns/doc.md", Reason: "namespaced-only-grounds"}); err != nil {
		t.Fatal(err)
	}
	plain, err := reg.Get("default")
	if err != nil {
		t.Fatal(err)
	}
	if err := plain.Withdraw(raglit.Withdrawal{Path: "/plain/doc.md", Reason: "plain-only-grounds"}); err != nil {
		t.Fatal(err)
	}
	return reg
}

func TestProblemsHonorsProject(t *testing.T) {
	reg := twoIndexes(t)
	proj := projectFixtureDir(t, "MyProj")
	ctx := context.Background()

	out, err := problemsOp(reg, raglit.Home(t.TempDir()))(ctx, &problemsIn{Index: "default", Project: proj})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Body.Problems) != 1 {
		t.Fatalf("problems = %v, want exactly the namespaced withdrawal", out.Body.Problems)
	}
	if !strings.Contains(out.Body.Problems[0].Detail, "namespaced-only-grounds") {
		t.Errorf("problem detail = %q, want the namespaced withdrawal, not the plain index", out.Body.Problems[0].Detail)
	}
	if out.Body.Counts[string(raglit.ProblemWithdrawn)] != 1 {
		t.Errorf("counts = %v, want one withdrawn", out.Body.Counts)
	}

	// Already-namespaced CLI form is a no-op, never double-prefixed.
	out, err = problemsOp(reg, raglit.Home(t.TempDir()))(ctx, &problemsIn{Index: "myproj__default", Project: proj})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Body.Problems) != 1 || !strings.Contains(out.Body.Problems[0].Detail, "namespaced-only-grounds") {
		t.Errorf("already-namespaced problems = %v, want the namespaced withdrawal", out.Body.Problems)
	}

	// Withdrawals list gains project the same way.
	wo, err := withdrawalsOp(reg)(ctx, &withdrawalsIn{Index: "default", Project: proj})
	if err != nil {
		t.Fatal(err)
	}
	if len(wo.Body.Withdrawals) != 1 || wo.Body.Withdrawals[0].Reason != "namespaced-only-grounds" {
		t.Errorf("withdrawals = %+v, want the namespaced withdrawal", wo.Body.Withdrawals)
	}

	// An unresolvable project is a 400, not a fall-through to the plain index.
	if _, err := problemsOp(reg, raglit.Home(t.TempDir()))(ctx, &problemsIn{Index: "default", Project: filepath.Join(t.TempDir(), "no-such-project")}); err == nil {
		t.Error("unresolvable project: want error, got nil")
	} else {
		var model *huma.ErrorModel
		if !errors.As(err, &model) || model.Status != http.StatusBadRequest {
			t.Errorf("unresolvable project: error %v is not a huma 400", err)
		}
	}
}

func TestProblemsNoProjectUnchanged(t *testing.T) {
	reg := twoIndexes(t)
	ctx := context.Background()

	out, err := problemsOp(reg, raglit.Home(t.TempDir()))(ctx, &problemsIn{Index: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Body.Problems) != 1 || !strings.Contains(out.Body.Problems[0].Detail, "plain-only-grounds") {
		t.Errorf("no-project problems = %v, want exactly the plain default withdrawal", out.Body.Problems)
	}

	wo, err := withdrawalsOp(reg)(ctx, &withdrawalsIn{Index: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if len(wo.Body.Withdrawals) != 1 || wo.Body.Withdrawals[0].Reason != "plain-only-grounds" {
		t.Errorf("no-project withdrawals = %+v, want the plain default withdrawal", wo.Body.Withdrawals)
	}
}

func TestJudgementsProjectHandlersUnchanged(t *testing.T) {
	dir := t.TempDir()
	js, err := raglit.OpenJudgements(raglit.AuditPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if err := js.PutRelation(raglit.Mark{A: "scan.pdf", B: "original.pdf", Kind: raglit.MarkCopy}); err != nil {
		t.Fatal(err)
	}
	if err := js.PutSlice(raglit.Slice{ID: "s1", Parent: "bundle.pdf", From: 1, To: 3}); err != nil {
		t.Fatal(err)
	}
	if err := js.Close(); err != nil {
		t.Fatal(err)
	}

	// Relations and slices still read the judgement store named by project,
	// exactly as before: no index namespacing is involved.
	rels, err := listRelationsOp(context.Background(), &relationsIn{Project: dir})
	if err != nil {
		t.Fatal(err)
	}
	if len(rels.Body.Relations) != 1 || rels.Body.Relations[0].Kind != string(raglit.MarkCopy) ||
		(rels.Body.Relations[0].A != "scan.pdf" || rels.Body.Relations[0].B != "original.pdf") &&
			(rels.Body.Relations[0].A != "original.pdf" || rels.Body.Relations[0].B != "scan.pdf") {
		t.Errorf("relations = %+v, want the recorded copy ruling", rels.Body.Relations)
	}
	sls, err := listSlicesOp(context.Background(), &slicesIn{Project: dir})
	if err != nil {
		t.Fatal(err)
	}
	if len(sls.Body.Slices) != 1 || sls.Body.Slices[0].ID != "s1" || sls.Body.Slices[0].Parent != "bundle.pdf" {
		t.Errorf("slices = %+v, want the recorded slice", sls.Body.Slices)
	}
}
