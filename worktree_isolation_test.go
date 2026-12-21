package raglit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/iodesystems/raglit/internal/testlong"
)

// TestTwoWorktreesRunTheSuiteAtOnce proves the D4 isolation spec: two
// linked git worktrees of this project can run the full test suite at once
// and both pass.
//
// The test is itself part of the suite the child worktrees run, so the
// children skip it via RAGLIT_WORKTREE_ISOLATION=1 (recursion guard).
func TestTwoWorktreesRunTheSuiteAtOnce(t *testing.T) {
	if os.Getenv("RAGLIT_WORKTREE_ISOLATION") == "1" {
		t.Skip("child worktree run of TestTwoWorktreesRunTheSuiteAtOnce")
	}

	// Two full ./... suite runs, in parallel, contend for CPU and the
	// build cache; under landing load the pair exceeds the 2m per-test
	// budget even though it finishes in well under a minute idle.
	p := testlong.Declare(t, "runs the full test suite in two linked worktrees in parallel", "worktrees")
	p.Total(2)

	root, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		t.Fatalf("git rev-parse --show-toplevel: %v", err)
	}
	repoRoot := strings.TrimSpace(string(root))

	tmp := t.TempDir()

	// The harness may mount the main checkout read-only, so `git worktree
	// add` against the real repo cannot register its admin dirs under the
	// common .git. Clone the committed tree into the writable tmpdir and
	// hang the two worktrees off the clone: same code at HEAD, same
	// isolation being proven.
	clone := filepath.Join(tmp, "repo")
	if out, err := exec.Command("git", "clone", "--quiet", repoRoot, clone).CombinedOutput(); err != nil {
		t.Fatalf("git clone %s: %v\n%s", repoRoot, err, out)
	}

	var worktrees []string
	for _, name := range []string{"wt-a", "wt-b"} {
		dir := filepath.Join(tmp, name)
		out, err := exec.Command("git", "-C", clone, "worktree", "add", "--detach", dir, "HEAD").CombinedOutput()
		if err != nil {
			t.Fatalf("git worktree add %s: %v\n%s", dir, err, out)
		}
		worktrees = append(worktrees, dir)
	}
	t.Cleanup(func() {
		for _, dir := range worktrees {
			exec.Command("git", "-C", clone, "worktree", "remove", "--force", dir).Run()
		}
	})

	type result struct {
		dir string
		out []byte
		err error
	}
	results := make([]result, len(worktrees))
	var wg sync.WaitGroup
	for i, dir := range worktrees {
		wg.Add(1)
		go func(i int, dir string) {
			defer wg.Done()
			cmd := exec.Command("go", "test", "-count=1", "-timeout", "600s", "./...")
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "RAGLIT_WORKTREE_ISOLATION=1")
			out, err := cmd.CombinedOutput()
			results[i] = result{dir: dir, out: out, err: err}
			p.Step(1)
		}(i, dir)
	}
	wg.Wait()

	for _, r := range results {
		if r.err != nil {
			t.Errorf("suite failed in worktree %s: %v\ntail of output:\n%s", r.dir, r.err, tailLines(string(r.out), 40))
		}
	}
}

func tailLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
