package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// The staleness check has to see a Go edit and ignore everything that cannot
// change what compiles — otherwise it either misses rebuilds or rebuilds on
// every log line written into the tree.
func TestSourceNewerThanSeesBuildInputsOnly(t *testing.T) {
	dir := t.TempDir()
	base := time.Now()
	write := func(rel string, mod time.Time) string {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mod, mod); err != nil {
			t.Fatal(err)
		}
		return p
	}
	write("old.go", base.Add(-time.Hour))
	if sourceNewerThan(dir, base) {
		t.Fatal("an untouched tree reported as stale — every run would rebuild")
	}
	write("notes.md", base.Add(time.Hour))
	if sourceNewerThan(dir, base) {
		t.Fatal("a markdown edit triggered a rebuild; it cannot change the binary")
	}
	write("sql/schema.sql", base.Add(time.Hour))
	if !sourceNewerThan(dir, base) {
		t.Fatal("an embedded schema change was missed — it IS compiled in")
	}
}

// .git churns constantly (index, ORIG_HEAD, logs). Walking it would report
// staleness after every git command and rebuild on a loop.
func TestSourceNewerThanPrunesGit(t *testing.T) {
	dir := t.TempDir()
	base := time.Now()
	git := filepath.Join(dir, ".git")
	if err := os.MkdirAll(git, 0o755); err != nil {
		t.Fatal(err)
	}
	// A .go file inside .git — hooks and sample files are real.
	p := filepath.Join(git, "hook.go")
	if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	future := base.Add(time.Hour)
	if err := os.Chtimes(p, future, future); err != nil {
		t.Fatal(err)
	}
	if sourceNewerThan(dir, base) {
		t.Fatal(".git was walked — every git command would trigger a rebuild")
	}
}

// A released build (no source stamp) must never rebuild anything, and neither
// must a spawned child or an explicit opt-out.
func TestSelfUpdateGuards(t *testing.T) {
	old := srcDir
	t.Cleanup(func() { srcDir = old })

	srcDir = ""
	if selfUpdateEnabled() {
		t.Error("a release build (no source stamp) would try to self-update")
	}
	srcDir = "/somewhere"
	for _, env := range []string{"RAGLIT_CHILD", "RAGLIT_AUTOBUILD_DONE"} {
		t.Setenv(env, "1")
		if selfUpdateEnabled() {
			t.Errorf("%s did not stop the self-update — a child rebuilding its parent's binary, or a re-exec loop", env)
		}
		t.Setenv(env, "")
	}
	t.Setenv("RAGLIT_NO_AUTOBUILD", "1")
	if selfUpdateEnabled() {
		t.Error("RAGLIT_NO_AUTOBUILD=1 did not opt out")
	}
}

// The daemon's guard has to be laxer than the CLI's, or it tracks its source
// once and never again: an auto-started daemon inherits RAGLIT_CHILD from the
// CLI that spawned it, and a daemon that re-execs would set AUTOBUILD_DONE.
func TestDaemonSelfUpdateOutlivesTheOneShotGuards(t *testing.T) {
	old := srcDir
	t.Cleanup(func() { srcDir = old })
	srcDir = "/somewhere"

	for _, env := range []string{"RAGLIT_CHILD", "RAGLIT_AUTOBUILD_DONE"} {
		t.Setenv(env, "1")
		if selfUpdateEnabled() {
			t.Errorf("%s must still stop the one-shot CLI path", env)
		}
		if !daemonSelfUpdateEnabled() {
			t.Errorf("%s disabled the daemon's watch — it would track source once, or never", env)
		}
		t.Setenv(env, "")
	}
	t.Setenv("RAGLIT_NO_AUTOBUILD", "1")
	if daemonSelfUpdateEnabled() {
		t.Error("RAGLIT_NO_AUTOBUILD=1 did not opt the daemon out")
	}
	t.Setenv("RAGLIT_NO_AUTOBUILD", "")
	srcDir = ""
	if daemonSelfUpdateEnabled() {
		t.Error("a release build (no source stamp) would watch for source it does not have")
	}
}

// The fingerprint is content, not mtime: touching a build input, or churning
// the build's own web/dist output, must leave it alone; editing a build
// input's bytes must change it. The git path must tell two edits to the same
// dirty file apart — porcelain status alone reads ` M` for both.
func TestTreeFingerprintChangesWithContentNotMtime(t *testing.T) {
	write := func(dir, rel, content string) string {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	touch := func(p string, mod time.Time) {
		if err := os.Chtimes(p, mod, mod); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("walk fallback", func(t *testing.T) {
		dir := t.TempDir()
		main := write(dir, "main.go", "package main\n")
		write(dir, "sql/schema.sql", "select 1;\n")
		write(dir, "notes.md", "not a build input\n")
		first := treeFingerprint(dir)
		if first == "" {
			t.Fatal("walk fingerprint was empty for a readable tree — unknown must not be the normal case")
		}
		// Mtime churn on a build input, same bytes: no change.
		touch(main, time.Now().Add(time.Hour))
		if got := treeFingerprint(dir); got != first {
			t.Fatalf("mtime-only change moved the fingerprint: %q -> %q", first, got)
		}
		// web/dist is build output: rewriting it must never retrigger.
		dist := write(dir, "web/dist/index.html", "built\n")
		if got := treeFingerprint(dir); got != first {
			t.Fatalf("adding web/dist moved the fingerprint: %q -> %q", first, got)
		}
		write(dir, "web/dist/index.html", "built again\n")
		touch(dist, time.Now().Add(time.Hour))
		if got := treeFingerprint(dir); got != first {
			t.Fatalf("web/dist churn moved the fingerprint: %q -> %q", first, got)
		}
		// A non-build input's bytes do not matter either.
		write(dir, "notes.md", "still not a build input\n")
		if got := treeFingerprint(dir); got != first {
			t.Fatalf("editing a non-build input moved the fingerprint: %q -> %q", first, got)
		}
		// Content of a build input: the fingerprint must move, and move again
		// for a second edit of the same file.
		write(dir, "main.go", "package main // v2\n")
		second := treeFingerprint(dir)
		if second == "" || second == first {
			t.Fatalf("editing main.go did not change the fingerprint: %q -> %q", first, second)
		}
		write(dir, "main.go", "package main // v3\n")
		if got := treeFingerprint(dir); got == second {
			t.Fatal("a second edit to the same file kept the fingerprint — status alone cannot see this")
		}
		// A new build input changes it too.
		write(dir, "extra.go", "package main\n")
		if got := treeFingerprint(dir); got == second {
			t.Fatal("adding a build input kept the fingerprint")
		}
	})

	t.Run("git HEAD plus dirty hash", func(t *testing.T) {
		if _, err := exec.LookPath("git"); err != nil {
			t.Skip("git not available")
		}
		dir := t.TempDir()
		run := func(args ...string) {
			t.Helper()
			cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.email=test@example.invalid", "-c", "user.name=test"}, args...)...)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}
		run("init", "-q")
		main := write(dir, "main.go", "package main // v1\n")
		run("add", ".")
		run("commit", "-qm", "v1")
		clean := treeFingerprint(dir)
		if clean == "" {
			t.Fatal("git fingerprint was empty for a clean committed tree")
		}
		// Mtime churn on the committed file: no change.
		touch(main, time.Now().Add(time.Hour))
		if got := treeFingerprint(dir); got != clean {
			t.Fatalf("mtime-only change moved the git fingerprint: %q -> %q", clean, got)
		}
		// web/dist churn (untracked, in the real tree) must not move it.
		write(dir, "web/dist/index.html", "built\n")
		if got := treeFingerprint(dir); got != clean {
			t.Fatalf("web/dist churn moved the git fingerprint: %q -> %q", clean, got)
		}
		// Two successive edits to the same dirty file: porcelain reads ` M`
		// for both, so only the content hash distinguishes them.
		write(dir, "main.go", "package main // v2\n")
		dirty1 := treeFingerprint(dir)
		if dirty1 == "" || dirty1 == clean {
			t.Fatalf("dirtying main.go did not change the git fingerprint: %q -> %q", clean, dirty1)
		}
		write(dir, "main.go", "package main // v3\n")
		dirty2 := treeFingerprint(dir)
		if dirty2 == "" || dirty2 == dirty1 {
			t.Fatalf("second edit to the same dirty file kept the git fingerprint: %q", dirty1)
		}
		// A non-build input edit must not move it.
		write(dir, "notes.md", "not a build input\n")
		if got := treeFingerprint(dir); got != dirty2 {
			t.Fatalf("editing a non-build input moved the git fingerprint: %q -> %q", dirty2, got)
		}
		// Committing moves HEAD, and so the fingerprint.
		run("add", ".")
		run("commit", "-qm", "v3")
		if got := treeFingerprint(dir); got == dirty2 || got == clean {
			t.Fatalf("commit did not change the git fingerprint: %q -> %q", dirty2, got)
		}
	})

	t.Run("unknown is empty", func(t *testing.T) {
		if got := treeFingerprint(""); got != "" {
			t.Errorf("treeFingerprint(\"\") = %q, want \"\" (unknown)", got)
		}
		if got := treeFingerprint(filepath.Join(t.TempDir(), "absent")); got != "" {
			t.Errorf("treeFingerprint(missing) = %q, want \"\" (unknown)", got)
		}
		// A path that is a file, not a tree, is unknown too.
		p := filepath.Join(t.TempDir(), "file.go")
		if err := os.WriteFile(p, []byte("package main\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := treeFingerprint(p); got != "" {
			t.Errorf("treeFingerprint(file) = %q, want \"\" (unknown)", got)
		}
	})
}

// Staleness has to be measured against the RUNNING image, not the file's mtime.
// `make install` rewrites the file, leaving it newer than the source and
// identical to nothing the daemon is executing — measured by mtime alone it
// reads "up to date" while serving an image two commits behind, which is what
// it did.
func TestHashFileSeesAReplacedBinary(t *testing.T) {
	p := filepath.Join(t.TempDir(), "raglit")
	if err := os.WriteFile(p, []byte("build one"), 0o755); err != nil {
		t.Fatal(err)
	}
	first := hashFile(p)
	if first == "" {
		t.Fatal("hashFile could not read a file it just wrote")
	}
	// Rewritten with a NEWER mtime, as an install would leave it.
	if err := os.WriteFile(p, []byte("build two"), 0o755); err != nil {
		t.Fatal(err)
	}
	if hashFile(p) == first {
		t.Fatal("a replaced binary hashed the same — the daemon would never adopt it")
	}
	if hashFile(filepath.Join(t.TempDir(), "absent")) != "" {
		t.Error("a missing file returned a hash")
	}
}
