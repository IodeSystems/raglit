package raglit

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"testing"
)

// TestChangedGoFilesAreGofmtClean is the hand-off formatting gate.
//
// Whitespace-only refusals waste a review round: a reviewer should spend
// that round on substance. So formatting runs in the dev hand-off, before
// the change is presented, via `make fmt`, and this test is the check that
// the hand-off actually happened. It enumerates the Go files changed
// against main — the same set `make fmt` formats — runs `gofmt -s -l` on
// them, and fails naming every offender, with the `gofmt -s -d` diff to
// inspect it.
//
// The set is changed files only, never the whole tree, so pre-existing
// unformatted files on base do not fail a change that did not touch them.
// The enumeration covers committed changes (main...HEAD), staged and
// unstaged changes against HEAD, and untracked .go files: a hand-off made
// before committing must be gated too, not pass because HEAD has not moved
// yet. The worktree leg is against HEAD, not main, so files main changed
// since this branch was cut are not mistaken for this change's files. It
// skips only when git or the main ref is unavailable, naming the
// reason; a gofmt failure is a failure, not a skip.
func TestChangedGoFilesAreGofmtClean(t *testing.T) {
	files := changedGoFiles(t)
	if len(files) == 0 {
		t.Log("no Go files changed against main; nothing to check")
		return
	}

	var stderr bytes.Buffer
	cmd := exec.Command("gofmt", append([]string{"-s", "-l"}, files...)...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("running gofmt -s -l on changed Go files: %v: %s",
			err, strings.TrimSpace(stderr.String()))
	}

	var offenders []string
	for _, line := range strings.Split(string(out), "\n") {
		if f := strings.TrimSpace(line); f != "" {
			offenders = append(offenders, f)
		}
	}
	for _, f := range offenders {
		t.Errorf("%s is not gofmt -s clean — run `gofmt -s -d %s` to see the diff, or `make fmt` to fix it", f, f)
	}
}

// changedGoFiles returns the sorted, de-duplicated set of existing Go
// files changed against main, by the three git enumerations described on
// TestChangedGoFilesAreGofmtClean. It skips the test when any enumeration
// fails — git or the main ref being unavailable — naming the reason.
func changedGoFiles(t *testing.T) []string {
	t.Helper()

	gitLines := func(args ...string) ([]string, error) {
		var stderr bytes.Buffer
		cmd := exec.Command("git", args...)
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("git %s: %w: %s",
				strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
		}
		var lines []string
		for _, line := range strings.Split(string(out), "\n") {
			if f := strings.TrimSpace(line); f != "" {
				lines = append(lines, f)
			}
		}
		return lines, nil
	}

	committed, err := gitLines("diff", "--name-only", "--diff-filter=ACMR", "main...HEAD", "--", "*.go")
	if err != nil {
		t.Skipf("skipping gofmt gate: changed Go files unavailable from git diff main...HEAD (git or main ref unavailable): %v", err)
	}
	worktree, err := gitLines("diff", "--name-only", "--diff-filter=ACMR", "HEAD", "--", "*.go")
	if err != nil {
		t.Skipf("skipping gofmt gate: changed Go files unavailable from git diff HEAD (git unavailable): %v", err)
	}
	untracked, err := gitLines("ls-files", "--others", "--exclude-standard", "--", "*.go")
	if err != nil {
		t.Skipf("skipping gofmt gate: untracked Go files unavailable from git ls-files (git unavailable): %v", err)
	}

	seen := make(map[string]bool)
	var files []string
	for _, group := range [][]string{committed, worktree, untracked} {
		for _, f := range group {
			if !strings.HasSuffix(f, ".go") || seen[f] {
				continue
			}
			seen[f] = true
			// A path named by a diff but no longer on disk (deleted
			// after the diff was taken) is not something gofmt can
			// format; only existing files are checked.
			if info, err := os.Stat(f); err != nil || info.IsDir() {
				continue
			}
			files = append(files, f)
		}
	}
	sort.Strings(files)
	return files
}
