package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// The two rows this package promises, proved by COMPOSITION: the built binary is
// driven against a throwaway module in a temp dir, and the assertions are on what
// that binary printed and what its exit code was. Nothing here mirrors the parser
// — a fixture that echoed the expected lines back would pass whatever main.go did.
//
// The fixture module is deliberately outside the raglit module: own go.mod, no
// requires, GOPROXY=off and GOWORK=off, so a run cannot reach the network or be
// rewritten by a parent workspace, and its packages are named so the qualified
// output can be written down literally.

const fixtureModule = "example.com/fixture"

// goVersion is the repo's own `go` directive, so the fixture asks for no version
// the toolchain here does not already have.
func goVersion(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "go.mod"))
	if err != nil {
		t.Fatalf("read the repo's go.mod: %v", err)
	}
	for _, line := range strings.Split(string(b), "\n") {
		if f := strings.Fields(line); len(f) == 2 && f[0] == "go" {
			return f[1]
		}
	}
	t.Fatal("the repo's go.mod declares no go directive")
	return ""
}

// fixture writes a throwaway module and returns its root.
func fixture(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	mod := "module " + fixtureModule + "\n\ngo " + goVersion(t) + "\n"
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(mod), 0o644); err != nil {
		t.Fatalf("write fixture go.mod: %v", err)
	}
	for rel, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir for %s: %v", rel, err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	return dir
}

// buildT compiles the entry point and returns its path.
func buildT(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go not on PATH")
	}
	bin := filepath.Join(t.TempDir(), "t")
	cmd := exec.Command("go", "build", "-o", bin, ".")
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("go build ./cmd/t: %v", err)
	}
	return bin
}

// runT drives the built binary in dir with the given verb and returns its
// stdout, stderr and exit code. The fixture's environment is closed off: no
// proxy, no parent workspace.
func runT(t *testing.T, bin, dir, verb string, extraEnv ...string) (string, string, int) {
	t.Helper()
	cmd := exec.Command(bin, verb)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GOPROXY=off", "GOWORK=off", "GOFLAGS=-mod=mod")
	cmd.Env = append(cmd.Env, extraEnv...)
	var out, errb strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &errb
	err := cmd.Run()
	code := 0
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("run t: %v", err)
		}
		code = ee.ExitCode()
	}
	return out.String(), errb.String(), code
}

// sortedLines is stdout as a sorted slice: the row promises the SET of lines,
// not their order, and a suite's package order is not this package's business.
func sortedLines(s string) []string {
	var lines []string
	for _, l := range strings.Split(strings.TrimSpace(s), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	sort.Strings(lines)
	return lines
}

// wantSorted is the same shape applied to the expectation, so the two are
// comparable.
func wantSorted(want ...string) []string {
	sort.Strings(want)
	return want
}

func equalLines(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// TestListVerbPrintsEveryTestNameAndRunsNone — `t list` prints every test name
// in the repository, qualified by package, and runs none of them.
//
// The absence half is the marker file: a fixture test writes one when it runs.
// Its absence after `list` is the proof that nothing was executed, which no
// amount of reading stdout can show.
func TestListVerbPrintsEveryTestNameAndRunsNone(t *testing.T) {
	bin := buildT(t)
	dir := fixture(t, map[string]string{
		"alpha/alpha_test.go": `package alpha

import (
	"os"
	"testing"
)

func TestAlphaPass(t *testing.T) {
	if p := os.Getenv("T_MARKER"); p != "" {
		_ = os.WriteFile(p, []byte("ran"), 0o644)
	}
}

func TestAlphaSecond(t *testing.T) {}
`,
		"beta/beta_test.go": `package beta

import "testing"

func TestBetaPass(t *testing.T) {}
`,
		// A package with no test file at all: it must contribute no line.
		"plain/plain.go": "package plain\n",
	})
	marker := filepath.Join(dir, "marker")

	out, _, code := runT(t, bin, dir, "list", "T_MARKER="+marker)
	if code != 0 {
		t.Fatalf("t list exited %d, want 0\nstdout:\n%s", code, out)
	}

	got := sortedLines(out)
	want := wantSorted(
		fixtureModule+"/alpha.TestAlphaPass",
		fixtureModule+"/alpha.TestAlphaSecond",
		fixtureModule+"/beta.TestBetaPass",
	)
	// The exact set IS the "no ok/? summary noise, no line for a package with no
	// test files" assertion: a summary line would be an extra element.
	if !equalLines(got, want) {
		t.Errorf("t list printed\n  %v\nwant\n  %v", got, want)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Errorf("the fixture test ran during `t list`: %s exists — list must run none", marker)
	} else if !os.IsNotExist(err) {
		t.Errorf("stat %s: %v", marker, err)
	}
}

// TestRunVerbReportsOneLinePerTest — `t run` runs the whole suite and prints
// exactly one result line per test, `<pkg>.<Test> <pass|fail|skip>`, with
// subtests qualified as `<pkg>.<Parent>/<Sub>`, and exits non-zero when anything
// failed.
func TestRunVerbReportsOneLinePerTest(t *testing.T) {
	bin := buildT(t)

	t.Run("a failing subtest exits non-zero and reports every test", func(t *testing.T) {
		dir := fixture(t, map[string]string{
			"alpha/alpha_test.go": `package alpha

import "testing"

func TestPass(t *testing.T) {}

func TestFails(t *testing.T) { t.Errorf("boom") }
`,
			"beta/beta_test.go": `package beta

import "testing"

func TestSub(t *testing.T) {
	t.Run("one", func(t *testing.T) {})
	t.Run("two", func(t *testing.T) { t.Errorf("boom") })
}

func TestSkips(t *testing.T) { t.Skip("not today") }
`,
			"plain/plain.go": "package plain\n",
		})

		out, _, code := runT(t, bin, dir, "run")
		if code == 0 {
			t.Errorf("t run exited 0 over a failing suite; want non-zero\nstdout:\n%s", out)
		}
		got := sortedLines(out)
		want := wantSorted(
			fixtureModule+"/alpha.TestPass pass",
			fixtureModule+"/alpha.TestFails fail",
			fixtureModule+"/beta.TestSub fail",
			fixtureModule+"/beta.TestSub/one pass",
			fixtureModule+"/beta.TestSub/two fail",
			fixtureModule+"/beta.TestSkips skip",
		)
		if !equalLines(got, want) {
			t.Errorf("t run printed\n  %v\nwant\n  %v", got, want)
		}
	})

	t.Run("an all-pass fixture exits zero with pass lines only", func(t *testing.T) {
		dir := fixture(t, map[string]string{
			"alpha/alpha_test.go": `package alpha

import "testing"

func TestOne(t *testing.T) {}
func TestTwo(t *testing.T) {}
`,
		})
		out, _, code := runT(t, bin, dir, "run")
		if code != 0 {
			t.Errorf("t run exited %d over an all-pass fixture, want 0\nstdout:\n%s", code, out)
		}
		got := sortedLines(out)
		want := wantSorted(
			fixtureModule+"/alpha.TestOne pass",
			fixtureModule+"/alpha.TestTwo pass",
		)
		if !equalLines(got, want) {
			t.Errorf("t run printed\n  %v\nwant\n  %v", got, want)
		}
		for _, l := range got {
			if !strings.HasSuffix(l, " pass") {
				t.Errorf("t run printed %q on an all-pass fixture; want pass lines only", l)
			}
		}
	})
}
