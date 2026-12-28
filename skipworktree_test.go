package raglit

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// A skip-worktree file is dropped by PlanSources and by IndexTree even
// though it is still on disk: only the `git ls-files -t` S filter can
// explain that, not the per-file stat drop in indexTreeFiles. Removing
// the -t filtering from either call site re-admits the skip files and
// this test fails.
func TestPlanSourcesAndIndexTreeExcludeSkipWorktree(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		"control.md":      "control token text",
		"skip.md":         "skip token text",
		"skip space.md":   "skip space token text",
		"untracked.md":    "untracked token text",
	})
	git(t, root, "init", "-q")
	// Commit the tracked files, leaving untracked.md as an untracked (?).
	git(t, root, "add", "--", "control.md", "skip.md", "skip space.md")
	git(t, root, "commit", "-q", "-m", "initial")
	git(t, root, "update-index", "--skip-worktree", "--", "skip.md", "skip space.md")

	// The skip files are still on disk, so a stat-based exclusion cannot
	// be what keeps them out of either selection below.
	for _, name := range []string{"skip.md", "skip space.md"} {
		if _, err := os.Stat(filepath.Join(root, name)); err != nil {
			t.Fatalf("fixture: skip file %s should be on disk: %v", name, err)
		}
	}

	cfg := Config{Indexes: map[string]IndexConfig{
		"docs": {Roots: []Root{{Path: "."}}},
	}}
	plan, err := PlanSources(cfg, root)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := basenames(plan["docs"]), []string{"control.md", "untracked.md"}; !eqStrings(got, want) {
		t.Fatalf("PlanSources = %v, want %v", got, want)
	}

	s := treeStore(t)
	wantCounts(t, "IndexTree", indexTree(t, s, root, TreeOptions{}), 2, 0, 0, 0, 0)
}
