package raglit

import (
	"bytes"
	"errors"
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
// since this branch was cut are not mistaken for this change's files.
//
// A missing `main` ref degrades instead of skipping: the committed leg
// falls back to HEAD^/HEAD~1, and the worktree and untracked legs are
// always gathered, so an unformatted file in any of those legs still
// fails the gate. If no ancestor base exists at all (a single-commit
// tree with no parent), the committed leg is indistinguishable from
// base and is dropped — not replaced by an all-tracked scan, which
// would fail every hand-off on pre-existing unformatted files the
// change did not touch. It skips only when git or gofmt themselves are
// unavailable (or this is not a git work tree), naming the reason; a
// gofmt failure is a failure, not a skip.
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

// gitLinesFunc runs one git command and returns its non-empty output lines.
type gitLinesFunc func(args ...string) ([]string, error)

// committedLeg tries the committed-change enumerations in order —
// main...HEAD, then the parent HEAD^...HEAD, then HEAD~1...HEAD — and
// returns the first that succeeds. ok is false only when every ancestor
// base is unavailable, which the caller answers by dropping the
// committed leg rather than a skip.
func committedLeg(run gitLinesFunc) ([]string, bool) {
	for _, ref := range []string{"main...HEAD", "HEAD^...HEAD", "HEAD~1...HEAD"} {
		if lines, err := run("diff", "--name-only", "--diff-filter=ACMR", ref, "--", "*.go"); err == nil {
			return lines, true
		}
	}
	return nil, false
}

// changedGoFiles returns the sorted, de-duplicated set of existing Go
// files changed against main, by the enumerations described on
// TestChangedGoFilesAreGofmtClean. A missing ancestor base degrades to
// the parent, then to HEAD~1; if no ancestor base exists at all, the
// committed leg is dropped and only the worktree and untracked legs
// are checked, so a committed-only single-commit hand-off cannot be
// told from base and is not gated by this leg. It skips only when git
// or gofmt is unavailable, naming the reason.
func changedGoFiles(t *testing.T) []string {
	t.Helper()

	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("skipping gofmt gate: git unavailable: %v", err)
	}
	if _, err := exec.LookPath("gofmt"); err != nil {
		t.Skipf("skipping gofmt gate: gofmt unavailable: %v", err)
	}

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
	if _, err := gitLines("rev-parse", "--git-dir"); err != nil {
		t.Skipf("skipping gofmt gate: git unavailable or not a git work tree: %v", err)
	}

	var groups [][]string
	if committed, ok := committedLeg(gitLines); ok {
		groups = append(groups, committed)
	} else {
		// No ancestor base at all (isolated single-commit hand-off,
		// no main and no parent): a committed-only change cannot be
		// told from base in this tree, and an all-tracked scan would
		// fail on pre-existing unformatted files the change did not
		// touch (37 such files measured on base). Drop the committed
		// leg and rely on the worktree and untracked legs below.
		t.Logf("gofmt gate: no ancestor base (main, HEAD^, HEAD~1 unavailable); checking worktree and untracked legs only")
	}

	// The worktree and untracked legs are always gathered, even when
	// the committed leg degraded: an uncommitted or untracked
	// unformatted file must still fail the gate.
	worktree, err := gitLines("diff", "--name-only", "--diff-filter=ACMR", "HEAD", "--", "*.go")
	if err != nil {
		t.Logf("gofmt gate: worktree leg unavailable (%v); continuing with other legs", err)
	} else {
		groups = append(groups, worktree)
	}
	untracked, err := gitLines("ls-files", "--others", "--exclude-standard", "--", "*.go")
	if err != nil {
		t.Logf("gofmt gate: untracked leg unavailable (%v); continuing with other legs", err)
	} else {
		groups = append(groups, untracked)
	}

	seen := make(map[string]bool)
	var files []string
	for _, group := range groups {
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

// TestCommittedLegDegradesToParent proves the committed leg does not stop
// at a missing main ref: when main...HEAD fails, HEAD^...HEAD is used.
func TestCommittedLegDegradesToParent(t *testing.T) {
	run := func(args ...string) ([]string, error) {
		switch ref := args[3]; ref {
		case "main...HEAD":
			return nil, errors.New("fatal: bad revision 'main...HEAD'")
		case "HEAD^...HEAD":
			return []string{"a.go"}, nil
		default:
			t.Fatalf("committedLeg consulted %q after HEAD^ succeeded", ref)
			return nil, nil
		}
	}
	lines, ok := committedLeg(run)
	if !ok {
		t.Fatal("committedLeg reported no ancestor base although HEAD^...HEAD succeeded")
	}
	if len(lines) != 1 || lines[0] != "a.go" {
		t.Fatalf("committedLeg = %v, want [a.go] from the parent leg", lines)
	}
}

// TestCommittedLegNoAncestor proves that when every ancestor base fails,
// committedLeg reports no base (so the caller drops the committed leg
// and checks only the worktree and untracked legs, leaving a
// committed-only single-commit hand-off ungated by that leg) instead
// of returning an empty set that would pass by silence.
func TestCommittedLegNoAncestor(t *testing.T) {
	seen := []string{}
	run := func(args ...string) ([]string, error) {
		seen = append(seen, args[3])
		return nil, errors.New("fatal: bad revision")
	}
	if lines, ok := committedLeg(run); ok || lines != nil {
		t.Fatalf("committedLeg = %v, %v; want nil, false when no ancestor base exists", lines, ok)
	}
	want := []string{"main...HEAD", "HEAD^...HEAD", "HEAD~1...HEAD"}
	if strings.Join(seen, ",") != strings.Join(want, ",") {
		t.Fatalf("committedLeg tried %v, want %v in order", seen, want)
	}
}
