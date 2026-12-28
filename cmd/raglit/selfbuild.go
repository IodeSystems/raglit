package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Dev self-update — a source-stamped raglit rebuilds itself when the tree
// changed, then re-execs the fresh binary.
//
// Ported from dun, for the same reason and with the same guards: edit source,
// run the command again, and you transparently get the new build. What it
// prevents is not hypothetical here. A `raglit` twenty commits behind sat on
// PATH shadowing a current one, and answered `withdraw` with "unknown command"
// — a feature that existed, in a binary nobody had replaced.
//
// Guards:
//
//   - srcDir is stamped ONLY by `make build|install`. A plain
//     `go install ./cmd/raglit` leaves it empty → self-update is a no-op, which
//     is what a release build should do.
//   - RAGLIT_CHILD is set on every spawned subprocess (the auto-started daemon),
//     so a child never rebuilds a binary its parent just built.
//   - RAGLIT_AUTOBUILD_DONE guards the one re-exec after a rebuild (no loop).
//   - RAGLIT_NO_AUTOBUILD=1 disables it entirely.
//   - A build failure — a dirty tree mid-edit is the normal case — is not fatal:
//     warn and run the binary that exists.
//
// One difference from dun, and it is the whole reason this file is not a copy:
// raglit's long-lived process owns a JOB QUEUE. Re-execing it mid-ingest aborts
// the running job, which reclaimOrphanedJobs then marks errored and deliberately
// does NOT requeue. So the daemon rebuilds on its own schedule and re-execs only
// when the queue is idle — see daemonSelfUpdate.

// srcDir is the module directory, stamped at build time (see Makefile). Empty
// for released/plain builds → self-update disabled.
var srcDir = ""

// selfPath is this binary with symlinks resolved. `make install` links
// ~/.local/bin/raglit to the real binary, and on macOS os.Executable can return
// the link: a rebuild renamed over it would replace the link with a file and
// leave the real binary stale.
func selfPath() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(exe)
}

// selfUpdate rebuilds and re-execs if the source tree is newer than this binary.
// Called once at the top of main, before any command runs.
func selfUpdate() {
	if !selfUpdateEnabled() {
		return
	}
	exe, err := selfPath()
	if err != nil {
		return
	}
	st, err := os.Stat(exe)
	if err != nil || !sourceNewerThan(srcDir, st.ModTime()) {
		return // up to date, or cannot tell — proceed normally
	}
	fmt.Fprintln(os.Stderr, "raglit: source changed — rebuilding…")
	if err := rebuildRaglit(srcDir, exe); err != nil {
		fmt.Fprintf(os.Stderr, "raglit: rebuild failed (%v) — running the current binary\n", err)
		return
	}
	env := append(os.Environ(), "RAGLIT_AUTOBUILD_DONE=1")
	if err := syscall.Exec(exe, os.Args, env); err != nil {
		fmt.Fprintf(os.Stderr, "raglit: re-exec failed (%v) — running the current binary\n", err)
	}
}

func selfUpdateEnabled() bool {
	return srcDir != "" &&
		os.Getenv("RAGLIT_CHILD") == "" &&
		os.Getenv("RAGLIT_AUTOBUILD_DONE") == "" &&
		os.Getenv("RAGLIT_NO_AUTOBUILD") != "1" &&
		// RAGLIT_NO_AUTOSTART marks a probe (the unit's ExecStartPre) that must
		// only validate flags: it may not rebuild, and may not re-exec into a
		// build either. The supervised daemon itself never carries it — the
		// unit puts it on ExecStartPre only, not on ExecStart.
		os.Getenv("RAGLIT_NO_AUTOSTART") == ""
}

// rebuildRaglit rebuilds the binary at exe from srcDir, source-stamped so the
// result self-updates too.
func rebuildRaglit(srcDir, exe string) error {
	// A temp output, moved into place: `go build -o exe` truncates the target
	// first, so a failed build would leave a zero-length binary where a working
	// one was — and this binary is the one running the rebuild.
	tmp := exe + ".new"
	// Through the Makefile when it can, so the rebuilt binary embeds the real
	// UI; a bare go build embeds the committed placeholder page.
	build := exec.Command("make", "--no-print-directory", "stamped", "OUT="+tmp)
	if _, err := exec.LookPath("make"); err != nil || !hasNPM() {
		fmt.Fprintln(os.Stderr, "raglit: make or npm not found — rebuilding without the UI (the placeholder page is served)")
		build = exec.Command("go", "build",
			"-o", tmp,
			"-ldflags", "-X main.srcDir="+srcDir,
			"./cmd/raglit")
	}
	build.Dir = srcDir
	build.Stdout, build.Stderr = os.Stderr, os.Stderr
	if err := build.Run(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	// Rename over the running binary. Legal on Linux: the running process keeps
	// its inode, and the next exec picks up the new one.
	return os.Rename(tmp, exe)
}

func hasNPM() bool { _, err := exec.LookPath("npm"); return err == nil }

// sourceNewerThan reports whether any file that affects the build is newer than
// t. .git and testdata are pruned — neither changes what compiles.
func sourceNewerThan(dir string, t time.Time) bool {
	newer := false
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || newer {
			return err //nolint:nilerr // an unreadable corner must not claim staleness
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "testdata":
				return filepath.SkipDir
			}
			// Build OUTPUT: the stamped build writes it and puts the placeholder
			// back afterwards, so its mtimes say nothing about the source.
			if path == filepath.Join(dir, "web", "dist") {
				return filepath.SkipDir
			}
			return nil
		}
		if !buildInput(d.Name()) {
			return nil
		}
		if info, e := d.Info(); e == nil && info.ModTime().After(t) {
			newer = true
		}
		return nil
	})
	return newer
}

// buildInput reports whether a filename affects the compiled binary: Go source,
// the module files, the embedded schema and the UI source.
func buildInput(name string) bool {
	switch name {
	case "go.mod", "go.sum":
		return true
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".go", ".sql", ".html", ".css", ".js", ".ts", ".tsx":
		return true
	}
	return false
}

// treeFingerprint is a content identity for the source tree at dir: it
// changes when, and only when, the bytes that affect a build change. It is
// policy-free — it says nothing about whether to rebuild, only what the tree
// currently is — so the daemon's gate can compare it against the last attempt.
//
// In a git tree the identity is HEAD plus a hash of the dirty state over
// build inputs: each dirty build-input file's status and content hash.
// Porcelain status alone cannot tell two edits to the same file apart (both
// read ` M`), and HEAD alone cannot tell a dirty tree from a clean one, so
// both halves are needed. Outside git — the test fixtures, and a tree whose
// history is unavailable — it falls back to walking the build inputs and
// hashing path and content.
//
// web/dist, .git, node_modules and testdata are never inputs in either path:
// web/dist is the build's own output, and hashing it would let a build
// retrigger itself. Mtimes are never consulted — a file touched but not
// edited, or rewritten with identical bytes, keeps the same fingerprint.
// An empty result means unknown (no such directory, git state unreadable,
// a file unhashable); a caller must not treat unknown as "changed".
func treeFingerprint(dir string) string {
	if dir == "" {
		return ""
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return ""
	}
	if head, ok := gitHead(dir); ok {
		dirty, ok := gitDirtyHash(dir)
		if !ok {
			return ""
		}
		h := sha256.New()
		fmt.Fprintf(h, "git %s %s\n", head, dirty)
		return hex.EncodeToString(h.Sum(nil))
	}
	return walkFingerprint(dir)
}

// gitHead returns the HEAD commit of the repository containing dir, or ok=false
// when there is no readable HEAD — no repository, no commits yet, or no git.
func gitHead(dir string) (string, bool) {
	if _, err := exec.LookPath("git"); err != nil {
		return "", false
	}
	out, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output()
	if err != nil {
		return "", false
	}
	head := strings.TrimSpace(string(out))
	if head == "" || strings.ContainsAny(head, " \t\r\n") {
		return "", false
	}
	return head, true
}

// gitDirtyHash hashes the dirty build inputs of the repository containing
// dir: for each, its porcelain XY status and the hash of its current content
// (or an "absent" marker for a deletion). Non-build inputs are ignored, so
// editing a note or churning web/dist leaves the hash alone. ok=false when
// the dirty state cannot be read, which makes the whole fingerprint unknown
// rather than pretending the tree is clean.
func gitDirtyHash(dir string) (string, bool) {
	if _, err := exec.LookPath("git"); err != nil {
		return "", false
	}
	rootOut, err := exec.Command("git", "-C", dir, "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return "", false
	}
	root := strings.TrimSpace(string(rootOut))
	if root == "" {
		return "", false
	}
	out, err := exec.Command("git", "-C", root, "status", "--porcelain=v1", "--untracked-files=all").Output()
	if err != nil {
		return "", false
	}
	type dirtyEntry struct{ xy, rel string }
	var entries []dirtyEntry
	for _, line := range strings.Split(string(out), "\n") {
		if line == "" {
			continue
		}
		if len(line) < 4 || line[2] != ' ' {
			return "", false
		}
		rel := line[3:]
		if idx := strings.LastIndex(rel, " -> "); idx >= 0 {
			rel = rel[idx+4:] // a rename reports "old -> new"; the new path is the tree's
		}
		if len(rel) >= 2 && rel[0] == '"' {
			if unquoted, err := strconv.Unquote(rel); err == nil {
				rel = unquoted
			}
		}
		if !fingerprintInput(rel) {
			continue
		}
		entries = append(entries, dirtyEntry{xy: line[:2], rel: rel})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].rel < entries[j].rel })
	h := sha256.New()
	for _, e := range entries {
		full := filepath.Join(root, filepath.FromSlash(e.rel))
		info, err := os.Stat(full)
		switch {
		case err != nil && os.IsNotExist(err):
			fmt.Fprintf(h, "%s %s absent\n", e.xy, e.rel)
		case err != nil || info.IsDir():
			return "", false
		default:
			sum := hashFile(full)
			if sum == "" {
				return "", false
			}
			fmt.Fprintf(h, "%s %s %s\n", e.xy, e.rel, sum)
		}
	}
	return hex.EncodeToString(h.Sum(nil)), true
}

// walkFingerprint hashes path and content over every build input under dir,
// pruning the same directories sourceNewerThan prunes. It is the non-git
// fallback for treeFingerprint. "" when a file cannot be hashed or the walk
// fails: unknown, not an empty tree.
func walkFingerprint(dir string) string {
	h := sha256.New()
	unknown := false
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			unknown = true
			return nil
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "testdata":
				if path != dir {
					return filepath.SkipDir
				}
			}
			if path == filepath.Join(dir, "web", "dist") {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			unknown = true
			return nil
		}
		if !fingerprintInput(filepath.ToSlash(rel)) {
			return nil
		}
		sum := hashFile(path)
		if sum == "" {
			unknown = true
			return nil
		}
		fmt.Fprintf(h, "%s\x00%s\n", filepath.ToSlash(rel), sum)
		return nil
	})
	if err != nil || unknown {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

// fingerprintInput reports whether a slash-separated path relative to a tree
// root can affect the compiled binary: a build input (see buildInput) outside
// .git, node_modules, testdata and the top-level web/dist build output. The
// git and walk paths share it so both agree on what counts as the tree.
func fingerprintInput(rel string) bool {
	if rel == "" || rel == "." {
		return false
	}
	parts := strings.Split(rel, "/")
	for _, part := range parts[:len(parts)-1] {
		switch part {
		case ".git", "node_modules", "testdata":
			return false
		}
	}
	if len(parts) >= 2 && parts[0] == "web" && parts[1] == "dist" {
		return false
	}
	return buildInput(parts[len(parts)-1])
}

// daemonRebuildBackoffBase is the wait before retrying a fingerprint whose
// rebuild just failed. It doubles per consecutive failure of that same
// fingerprint, up to daemonRebuildBackoffCap, so a tree that does not build
// is retried a handful of times an hour, not once every poll.
const daemonRebuildBackoffBase = 30 * time.Second

// daemonRebuildBackoffCap bounds daemonRebuildBackoff: 8 minutes. Long
// enough that a broken tree costs at most one build per cap, short enough
// that fixing the tree is picked up without restarting the daemon.
const daemonRebuildBackoffCap = 8 * time.Minute

// daemonRebuildBackoff returns how long to wait after the failures-th
// consecutive failure of one fingerprint (failures >= 1): base, 2*base,
// 4*base, ... capped at daemonRebuildBackoffCap.
func daemonRebuildBackoff(failures int) time.Duration {
	if failures < 1 {
		return daemonRebuildBackoffBase
	}
	d := daemonRebuildBackoffBase
	for i := 1; i < failures; i++ {
		if d >= daemonRebuildBackoffCap/2 {
			return daemonRebuildBackoffCap
		}
		d *= 2
	}
	if d > daemonRebuildBackoffCap {
		return daemonRebuildBackoffCap
	}
	return d
}

// daemonRebuildGate decides whether the daemon may rebuild for a tree
// fingerprint, from the last attempt — success or failure. It is the
// replacement for the mtime gate the daemon used to use: a failed build
// never advanced the binary's mtime, and the stamped rule's `git checkout
// -- web/dist` re-armed that gate on every turn, so one broken tree rebuilt
// on every poll. Content does not churn that way: web/dist is not a
// fingerprint input, and a fingerprint only moves when build inputs do.
//
// A changed fingerprint re-arms immediately, whatever backoff is running.
// The same fingerprint after a success never rebuilds again in this
// process; after a failure it rebuilds only once its backoff has elapsed,
// and each retry starts from the base interval again only when the
// fingerprint itself changed.
type daemonRebuildGate struct {
	lastFingerprint     string
	consecutiveFailures int
	nextRetryAt         time.Time
}

func (g *daemonRebuildGate) due(now time.Time, fingerprint string) bool {
	if fingerprint == "" {
		return false // unknown: never treat unreadable as changed
	}
	if fingerprint != g.lastFingerprint {
		return true
	}
	if g.consecutiveFailures == 0 {
		return false // last attempt succeeded; same tree, nothing to redo
	}
	return !now.Before(g.nextRetryAt)
}

func (g *daemonRebuildGate) recordSuccess(fingerprint string) {
	g.lastFingerprint = fingerprint
	g.consecutiveFailures = 0
	g.nextRetryAt = time.Time{}
}

func (g *daemonRebuildGate) recordFailure(now time.Time, fingerprint string) {
	if fingerprint != g.lastFingerprint {
		g.consecutiveFailures = 0 // a new fingerprint starts its own backoff
	}
	g.lastFingerprint = fingerprint
	g.consecutiveFailures++
	g.nextRetryAt = now.Add(daemonRebuildBackoff(g.consecutiveFailures))
}

// daemonRebuildAttempt performs at most one rebuild for fingerprint at now,
// through gate. It returns whether it attempted. A failure is recorded
// against the fingerprint and reported exactly once — for this attempt —
// however many polls pass during the backoff that follows.
func daemonRebuildAttempt(gate *daemonRebuildGate, now time.Time, fingerprint string, rebuild func() error, report func(error)) bool {
	if !gate.due(now, fingerprint) {
		return false
	}
	if err := rebuild(); err != nil {
		gate.recordFailure(now, fingerprint)
		report(err)
		return true
	}
	gate.recordSuccess(fingerprint)
	return true
}

// daemonSelfUpdate keeps the long-lived daemon on the current source, and is
// where raglit departs from dun.
//
// dun's launcher rebuilds and pushes a "reload" that its sessions act on when
// they choose. raglit's daemon has no such conversation with its work: it owns a
// queue, and re-execing mid-ingest aborts the running job. reclaimOrphanedJobs
// then marks it errored and deliberately does NOT requeue it — a job may have
// been killed BY its document, so retrying on every start is a crash loop. So an
// eager re-exec would trade "the daemon is stale" for "the document silently
// failed", which is the worse of the two.
//
// It therefore rebuilds as soon as the source changes — the build is the slow
// part and it costs the queue nothing — and then drains the queue
// (raglit.Runner.Drain) before the re-exec: no new claims, running jobs finish
// or go back on the queue. It used to wait for an idle queue while the queue went on claiming,
// so a busy queue held the re-exec back without end.
func daemonSelfUpdate(drain func()) {
	if !daemonSelfUpdateEnabled() {
		return
	}
	exe, err := selfPath()
	if err != nil {
		return
	}
	// The hash of the image THIS PROCESS is executing, taken before anything can
	// replace the file. Comparing source against the file's mtime is not enough:
	// `make install` and any CLI self-update rewrite the file, leaving it newer
	// than the source and identical to nothing this process is running. Measured
	// against mtime alone the daemon reads "up to date" while serving an image
	// two commits behind — which is exactly what it did.
	running := hashFile(exe)
	pending := false
	// The gate remembers the fingerprint of the last attempt, success or
	// failure, so a broken tree is not rebuilt on every poll. It lives in
	// this process: after a re-exec the new process attempts the current
	// fingerprint once, and a deterministic rebuild of the same tree then
	// yields the same binary hash, so the adoption check below does not
	// fire a second re-exec for it.
	gate := &daemonRebuildGate{}
	for range time.Tick(daemonWatchInterval) {
		if !pending {
			daemonRebuildAttempt(gate, time.Now(), treeFingerprint(srcDir),
				func() error {
					fmt.Fprintln(os.Stderr, "raglit daemon: source changed — rebuilding…")
					return rebuildRaglit(srcDir, exe)
				},
				func(err error) {
					fmt.Fprintf(os.Stderr, "raglit daemon: rebuild failed (%v) — staying on the current build\n", err)
				})
			// Adopt whatever is on disk, whoever built it — this daemon's own
			// rebuild, a `make install`, or a CLI that self-updated. The question
			// is only ever "is the file different from what I am running", and it
			// has one answer for all three.
			if h := hashFile(exe); h != "" && running != "" && h != running {
				pending = true
				fmt.Fprintln(os.Stderr, "raglit daemon: a newer binary is on disk — draining the queue, then restarting")
			}
		}
		if !pending {
			continue
		}
		drain()
		fmt.Fprintln(os.Stderr, "raglit daemon: queue drained — restarting into the new build")
		// Deliberately NOT setting RAGLIT_AUTOBUILD_DONE. That guard bounds the
		// CLI to one re-exec per invocation; on a process that lives for days it
		// would mean the daemon tracks its source exactly once and then never
		// again. Nothing loops here without it: after the exec the running image
		// and the file agree, so the adoption check does not fire again for the
		// same file.
		reexecFailed(syscall.Exec(exe, os.Args, os.Environ()))
	}
}

// reloadOnHUP re-execs the daemon on SIGHUP, after draining the queue: config,
// models and auth are read again from scratch, with the same PID, so systemd
// and launchd see no restart.
func reloadOnHUP(drain func()) {
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	<-hup
	fmt.Fprintln(os.Stderr, "raglit daemon: reload requested — draining the queue, then re-reading config")
	drain()
	exe, err := selfPath()
	if err == nil {
		err = syscall.Exec(exe, os.Args, os.Environ())
	}
	reexecFailed(err)
}

// reexecFailed exits after a re-exec that did not happen. Staying up is no
// longer an option: the drain has stopped the queue, and a daemon that serves
// but never ingests looks healthy while it does nothing. Exit non-zero so the
// unit restarts it (Restart=on-failure), or the next client starts a new one.
func reexecFailed(err error) {
	fmt.Fprintf(os.Stderr, "raglit daemon: re-exec failed (%v) after the queue drained — exiting\n", err)
	os.Exit(1)
}

// daemonSelfUpdateEnabled is deliberately laxer than the CLI's guard.
//
// RAGLIT_CHILD and RAGLIT_AUTOBUILD_DONE exist to stop a one-shot command
// rebuilding twice or rebuilding what its parent just built. Neither applies to
// a process that lives for days: an auto-started daemon inherits RAGLIT_CHILD
// from the CLI that spawned it, and a daemon that re-execs sets AUTOBUILD_DONE —
// so honouring them would mean the daemon tracks its source once, or never.
func daemonSelfUpdateEnabled() bool {
	return srcDir != "" && os.Getenv("RAGLIT_NO_AUTOBUILD") != "1"
}

// hashFile is the sha256 of a file, or "" when it cannot be read. Uncached, on
// purpose: the whole question is whether the bytes on disk changed.
func hashFile(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

// daemonWatchInterval is how often the daemon looks for source changes. dun uses
// two seconds for a TUI a person is watching; this walks a source tree on a box
// also running ingest, and nobody is waiting on the poll.
const daemonWatchInterval = 5 * time.Second
