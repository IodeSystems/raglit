package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	flag "github.com/spf13/pflag"

	"github.com/iodesystems/raglit"
)

// Daemon mode.
//
// `raglit daemon` is a long-running `serve` over HTTP: it owns the registry and
// runs the background ingest workers, and other invocations (ingest/search/
// status with --daemon or $RAGLIT_DAEMON) call INTO it instead of opening the
// SQLite files directly. That keeps one writer per index (no CLI contention with
// the workers) and lets ingest run in the background of a big job.
//
// Local-filesystem note: the daemon reads the paths it's given from ITS OWN
// filesystem (the client expands folders to absolute paths before sending), so
// local-file ingest works when client and daemon share a filesystem; http(s)://
// targets work from anywhere. Remote file UPLOAD is a later step. No auth yet —
// bind to localhost (the default) unless you add a proxy.

const defaultDaemonAddr = "127.0.0.1:7420"

// defaultDaemonPort is what an --addr entry with no port takes.
const defaultDaemonPort = "7420"

// runDaemon runs the gat multi-protocol daemon (httpd.go). The legacy stdlib
// net/http server + review routes were retired once httpd reached parity — the
// gat server serves the same paths (REST + review UI + OpenAPI + GraphQL) plus
// GraphQL/gRPC and branch endpoints.
func runDaemon(args []string) error { return runHttpd("daemon", args) }

// runReview is the same daemon, framed as the review UI with a banner.
func runReview(args []string) error {
	fmt.Fprintln(os.Stderr, "raglit review — status, job control, and OCR review UI")
	return runHttpd("review", args)
}

// isUnder reports whether path is within dir (both cleaned, absolute-ish). Used
// to bound page-image serving to the home's pages/ directory.
func isUnder(path, dir string) bool {
	if dir == "" {
		return false
	}
	ap, err1 := filepath.Abs(path)
	ad, err2 := filepath.Abs(dir)
	if err1 != nil || err2 != nil {
		return false
	}
	rel, err := filepath.Rel(ad, ap)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// searchMode is the mode one index searches in. An empty mode is hybrid where
// the index has embeddings and bm25 where it does not, so the default finds
// fragments by meaning without failing on an index that cannot.
func searchMode(st *raglit.Store, mode string) string {
	if mode == "" {
		if st.CanSearchByMeaning() {
			return "hybrid"
		}
		return "bm25"
	}
	return mode
}

// searchByMode dispatches bm25 (default) / vec / hybrid, optionally scoped to a
// path subtree (pathPrefix; empty = whole index).
func searchByMode(st *raglit.Store, q, mode, pathPrefix string, limit int) ([]raglit.Hit, error) {
	switch mode {
	case "vec":
		return st.VecSearchPath(context.Background(), q, pathPrefix, limit)
	case "hybrid":
		return st.HybridSearchPath(context.Background(), q, pathPrefix, limit)
	default:
		return st.SearchPath(q, pathPrefix, limit)
	}
}

// searchByFilter is searchByMode constrained by a SearchFilter (facet selection
// from the UI rail plus the path scope). Each layer applies the filter in its
// own WHERE, before the limit, so a selected facet value narrows both the hits
// and the other facets' counts (which the server computes over the same set).
func searchByFilter(ctx context.Context, st *raglit.Store, query, mode string, f raglit.SearchFilter, limit int) ([]raglit.Hit, error) {
	switch mode {
	case "vec":
		return st.VecSearchFiltered(ctx, query, f, limit)
	case "hybrid":
		return st.HybridSearchFiltered(ctx, query, f, limit)
	default:
		return st.SearchFiltered(query, f, limit)
	}
}

// aggregateStatus sums status across the named indexes.
func aggregateStatus(reg *raglit.Registry, names []string) raglit.Status {
	agg := raglit.NewStatus()
	for _, name := range names {
		st, err := reg.Existing(name) // status is a read: never create
		if err != nil {
			continue
		}
		s, err := st.IndexStatus()
		if err != nil {
			continue
		}
		agg.Documents += s.Documents
		agg.Fragments += s.Fragments
		agg.Done += s.Done
		agg.Running += s.Running
		agg.Pending += s.Pending
		agg.Failed += s.Failed
		agg.Prunable += s.Prunable
		agg.Identity.Pending += s.Identity.Pending
		agg.Identity.Running += s.Identity.Running
		agg.Identity.Done += s.Identity.Done
		agg.Identity.Skipped += s.Identity.Skipped
		agg.Identity.Failed += s.Identity.Failed
		if s.RatePerMin > agg.RatePerMin {
			agg.RatePerMin = s.RatePerMin
		}
		if s.LastIngestAt > agg.LastIngestAt {
			agg.LastIngestAt = s.LastIngestAt
		}
		agg.Items = append(agg.Items, s.Items...)
		// Lanes are summed across indexes because the LANE is the shared thing:
		// there is one heavy slot for the whole daemon, not one per index, so
		// "3 waiting in heavy" only means anything totalled.
		//
		// Every /status answer comes through here, single index included, so a
		// field that IndexStatus fills and this does not is simply absent from
		// the API — which is what happened: the per-lane queue was computed
		// correctly and reported as {} everywhere.
		for name, l := range s.Lanes {
			cur := agg.Lanes[name]
			cur.Pending += l.Pending
			cur.Running += l.Running
			cur.Slots = l.Slots // a property of the lane, not of the index
			agg.Lanes[name] = cur
		}
	}
	return agg
}

func queryInt(r *http.Request, key string, def int) int {
	if v := r.URL.Query().Get(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

// ── client side ────────────────────────────────────────────────────

// addDaemonFlag registers --daemon (default $RAGLIT_DAEMON). When set, a command
// routes to a running daemon instead of opening the index files directly.
func addDaemonFlag(fs *flag.FlagSet) *string {
	return fs.String("daemon", os.Getenv("RAGLIT_DAEMON"),
		"route to a running daemon (e.g. http://host:7420); default $RAGLIT_DAEMON")
}

// defaultDaemonURL is the shared per-user daemon every client ensures by default.
const defaultDaemonURL = "http://" + defaultDaemonAddr

// ensureDaemon returns a reachable shared-daemon base URL, auto-starting a LOCAL
// daemon if none is running — so every session/CLI is a thin client to ONE daemon
// (single writer + single worker pool + single LLM caller), never N processes
// opening the index in-process. Target: --daemon > $RAGLIT_DAEMON > config
// daemon_url, else the default localhost daemon. A REMOTE target that's down is an
// error (can't start it). Race-safe: concurrent starters collide on the port bind;
// the loser exits and everyone connects to the winner.
func ensureDaemon(flagVal string, homeOf func() raglit.Home) (string, error) {
	base, err := findDaemon(flagVal, homeOf)
	if err == nil {
		trustDaemon(base)
	}
	return base, err
}

func findDaemon(flagVal string, homeOf func() raglit.Home) (string, error) {
	base := resolveDaemon(flagVal, homeOf)
	if base == "" {
		// No explicit target: discover a running daemon from its state file, so one
		// on a non-default port is found instead of a duplicate spawned on 7420. Only
		// trust it if the pid is alive AND it answers health (guards a stale file).
		if st, ok := readDaemonState(raglit.DefaultRoot()); ok && pidAlive(st.PID) {
			u := "http://" + st.Addr
			if id, ok := probeDaemon(u); ok {
				warnSkew(id, u)
				return u, nil
			}
		}
		base = defaultDaemonURL
	}
	if id, ok := probeDaemon(base); ok {
		warnSkew(id, base)
		return base, nil
	}
	u, err := url.Parse(base)
	if err != nil {
		return "", fmt.Errorf("bad daemon url %q: %w", base, err)
	}
	if !isLoopback(u.Hostname()) {
		return "", fmt.Errorf("daemon at %s is unreachable and not local — start it there", base)
	}
	if err := startDaemonDetached(u.Host); err != nil {
		return "", fmt.Errorf("auto-start daemon: %w", err)
	}
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if daemonHealthy(base) {
			return base, nil
		}
		time.Sleep(150 * time.Millisecond)
	}
	return "", fmt.Errorf("auto-started daemon did not come up at %s (see %s)", base, filepath.Join(raglit.DefaultRoot(), "daemon.log"))
}

// daemonHealthy reports whether a daemon answers /api/health at base.
func daemonHealthy(base string) bool { _, ok := probeDaemon(base); return ok }

// probeDaemon answers /api/health and returns the daemon's build alongside its
// liveness. Liveness is the contract callers depend on; the build is what makes
// a version mismatch visible, and it costs nothing extra because every client
// already makes this call before routing anything.
//
// A daemon too old to report a build answers with the fields absent, which
// unmarshals to a zero buildID — indistinguishable from unstamped, and treated
// the same way: unknown, so say nothing.
func probeDaemon(base string) (buildID, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+"/api/health", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return buildID{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return buildID{}, false
	}
	var body struct {
		Revision  string `json:"revision"`
		BuildTime string `json:"build_time"`
		Modified  bool   `json:"modified"`
		ExeHash   string `json:"exe_hash"`
	}
	// A body that will not parse is not a health failure: the daemon answered
	// 200. Report it up, with an unknown build.
	if b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16)); err == nil {
		_ = json.Unmarshal(b, &body)
	}
	id := buildID{Revision: body.Revision, Modified: body.Modified, ExeHash: body.ExeHash}
	if body.BuildTime != "" {
		id.Time, _ = time.Parse(time.RFC3339, body.BuildTime)
	}
	return id, true
}

// warnSkewOnce prints the client/daemon build mismatch, at most once per
// process. ensureDaemon can be reached more than once in a single command, and
// the same three lines repeated reads as a fault in the warning rather than in
// the daemon.
var warnSkewOnce sync.Once

func warnSkew(daemon buildID, addr string) {
	warnSkewOnce.Do(func() {
		me := thisBuild
		// Only hash our own binary when the daemon offered one to compare it
		// against. Otherwise this is 40 MB of reading to answer nothing.
		if daemon.ExeHash != "" {
			me.ExeHash = exeHash()
		}
		if note := skewNote(me, daemon, addr); note != "" {
			fmt.Fprint(os.Stderr, note)
		}
	})
}

func isLoopback(host string) bool {
	if host == "localhost" || host == "" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// startDaemonDetached launches `raglit daemon --addr <addr>` as a detached process
// (own session, output appended to <root>/daemon.log) so the shared daemon
// outlives the client that started it.
//
// RAGLIT_NO_AUTOSTART suppresses the spawn instead: this is an auto-start
// only — an explicit --restart goes through spawnDaemonDetached directly and
// is unaffected. findDaemon probes for a live daemon before calling here, so
// the guard suppresses spawning, not use of a daemon that is already up.
func startDaemonDetached(addr string) error {
	if os.Getenv("RAGLIT_NO_AUTOSTART") != "" {
		return fmt.Errorf("auto-start suppressed: RAGLIT_NO_AUTOSTART is set")
	}
	return spawnDaemonDetached("daemon", []string{"--addr", addr})
}

// spawnDaemonDetached launches `raglit <subcmd> <args...>` detached (own session,
// output appended to <root>/daemon.log). Callers pass the flags the new daemon
// should run with: the auto-start path passes just --addr, while --restart
// replays the current invocation's flags so a restarted daemon keeps its config.
func spawnDaemonDetached(subcmd string, args []string) error {
	// Hand the job to systemd when a unit is installed for the daemon.
	//
	// Otherwise any command that wants a daemon and finds none quietly starts an
	// UNSUPERVISED one: the unit stays inactive, the replacement is parented to
	// init, and it dies with the next reboot — undoing `raglit service` without
	// anyone touching it. Observed three times in one afternoon, always one
	// second after the unit stopped.
	//
	// Only for the auto-start subcommand. --restart replays this invocation's
	// flags, which the unit's own ExecStart already fixes, and it is refused
	// under a unit anyway (see runHttpd).
	if subcmd == "daemon" {
		if started, err := startDaemonUnit(); started {
			return err
		}
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	root := raglit.DefaultRoot()
	if err := os.MkdirAll(root, 0o755); err != nil {
		return err
	}
	logf, err := os.OpenFile(filepath.Join(root, "daemon.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer logf.Close()
	cmd := exec.Command(exe, append([]string{subcmd}, args...)...)
	// RAGLIT_CHILD stops the spawned daemon rebuilding a binary its parent just
	// built — and, on the daemon in particular, rebuilding during startup before
	// it has bound a port.
	cmd.Env = append(os.Environ(), "RAGLIT_CHILD=1")
	cmd.Stdout, cmd.Stderr, cmd.Stdin = logf, logf, nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // detach from our session
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release() // keep it running after we exit
}

// startDaemonUnit starts the installed systemd user unit, reporting whether one
// exists at all. A unit that is present but refuses to start is an error worth
// surfacing: silently detaching instead would hide a broken unit behind a
// daemon that works until the next reboot.
func startDaemonUnit() (bool, error) {
	if runtime.GOOS == "darwin" {
		p, err := launchdPlistPath(serviceUnitName)
		if err != nil {
			return false, nil
		}
		if _, err := os.Stat(p); err != nil {
			return false, nil // no agent installed: detach as before
		}
		fmt.Fprintf(os.Stderr, "raglit: starting %s (a launchd agent supervises this daemon)\n", launchdLabel(serviceUnitName))
		return true, launchdCtl("start", serviceUnitName)
	}
	if _, err := exec.LookPath("systemctl"); err != nil {
		return false, nil
	}
	unit := serviceUnitName + ".service"
	out, err := exec.Command("systemctl", "--user", "show", unit, "-p", "LoadState", "--value").Output()
	if err != nil || strings.TrimSpace(string(out)) != "loaded" {
		return false, nil // no unit installed: detach as before
	}
	fmt.Fprintf(os.Stderr, "raglit: starting %s (a unit supervises this daemon)\n", unit)
	c := exec.Command("systemctl", "--user", "start", unit)
	c.Stdout, c.Stderr = os.Stderr, os.Stderr
	if err := c.Run(); err != nil {
		return true, fmt.Errorf("start %s: %w", unit, err)
	}
	return true, nil
}

// addClientFlags registers --daemon and --project, returning a resolver that
// yields (daemonURL, projectNamespace). It auto-starts the shared daemon if
// needed and wants a project name (flag or config "project") — that
// namespaces this client's indexes so projects don't collide on the shared
// daemon. With no project the URL still comes back, with errNoProject: a read
// goes on without one (readView). There is no in-process mode (USER
// 2026-10-30: always a daemon).
func addClientFlags(fs *flag.FlagSet) (resolve func(homeOf func() raglit.Home) (durl, ns string, err error)) {
	daemon := addDaemonFlag(fs)
	project := fs.String("project", "", `project name — namespaces this client's indexes on the shared daemon (required; default: config "project")`)
	return func(homeOf func() raglit.Home) (string, string, error) {
		durl, err := ensureDaemon(*daemon, homeOf)
		if err != nil {
			return "", "", err
		}
		ns, err := resolveProject(*project, homeOf)
		if err != nil {
			return durl, "", err // durl too: a read needs no project (readView)
		}
		return durl, ns, nil
	}
}

// errNoProject is a daemon client with no project name. Writes need one; a
// read goes on without (readView).
var errNoProject = errors.New("no project name")

// readView is the clientView for a command that reads: resolve's result, with
// a missing project allowed, and scope mode unless --project was given.
func readView(fs *flag.FlagSet, durl, ns string, err error, homeOf func() raglit.Home, shared []string) (clientView, error) {
	if err != nil && !(errors.Is(err, errNoProject) && durl != "") {
		return clientView{}, err
	}
	cv := clientView{ns: ns, shared: shared, claim: projectDirOf(homeOf())}
	if !fs.Changed("project") {
		if wd, err := os.Getwd(); err == nil {
			cv.cwd = wd
		}
	}
	return cv, nil
}

// resolveProject picks the project namespace: an explicit --project wins, else the
// home config's "project". Required in daemon mode — an empty result is an error
// (the shared daemon namespaces by project, so a client without one is refused).
func resolveProject(flagVal string, homeOf func() raglit.Home) (string, error) {
	raw := strings.TrimSpace(flagVal)
	if raw == "" {
		if cfg, _, _ := raglit.LoadConfig(homeOf()); cfg.Project != "" {
			raw = cfg.Project
		}
	}
	if raw == "" {
		return "", fmt.Errorf("%w — set \"project\" in %s (run `raglit init`) or pass --project. "+
			"The shared daemon namespaces every project's indexes by name so they don't collide; a client without one is refused. "+
			"Without one a client still reads (by directory or by name) but does not write.", errNoProject, homeOf().ConfigPath())
	}
	ns := raglit.NormalizeIndexName(raw)
	if ns == raglit.RootProject {
		return "", fmt.Errorf("project name %q is reserved: it means the indexes with no project", ns)
	}
	return ns, nil
}

// projectShared returns the home config's `shared` namespaces (normalized) — the
// other projects whose indexes this project also SEARCHES (e.g. common ~/doc).
// extra adds more, from --shared: a caller with no config of its own (dun)
// links another project's indexes that way.
func projectShared(homeOf func() raglit.Home, extra ...string) []string {
	cfg, _, _ := raglit.LoadConfig(homeOf())
	var out []string
	for _, s := range append(append([]string{}, cfg.Shared...), extra...) {
		if strings.TrimSpace(s) == "" {
			continue // don't let NormalizeIndexName turn "" into "default"
		}
		if n := raglit.NormalizeIndexName(s); !containsStr(out, n) {
			out = append(out, n)
		}
	}
	return out
}

// addSharedFlag adds --shared a,b: more namespaces, on top of the config's
// `shared`, with the same reach (search, and "<ns>:<index>" addressing).
func addSharedFlag(fs *flag.FlagSet) func() []string {
	v := fs.String("shared", "", `comma-separated project namespaces to also reach (adds to config "shared")`)
	return func() []string { return strings.Split(*v, ",") }
}

// daemonIngest queues targets. scope is the client's project directory (or
// ""): an index whose scopes were never set takes it.
func daemonIngest(base string, targets []string, index, title string, fresh, explain, analyze bool, scope string) error {
	body, _ := json.Marshal(map[string]any{"targets": targets, "index": index, "title": title, "fresh": fresh, "scope": scope, "explain": explain, "analyze": analyze})
	resp, err := http.Post(strings.TrimRight(base, "/")+"/ingest", "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("daemon ingest: %s", string(b))
	}
	fmt.Printf("%s\n", b)
	return nil
}

// daemonPostJSON POSTs body as JSON and returns the response body, erroring on a
// non-200 (with the daemon's error body). Used by the MCP client proxies.
func daemonPostJSON(base, path string, body any) ([]byte, error) {
	return daemonDo(base, http.MethodPost, path, body)
}

// daemonDo sends body as JSON with any method; daemonPostJSON's contract.
func daemonDo(base, method, path string, body any) ([]byte, error) {
	buf, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(method, strings.TrimRight(base, "/")+path, bytes.NewReader(buf))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("daemon %s: %s", path, string(b))
	}
	return b, nil
}

func daemonGet(base, path string, q url.Values) ([]byte, error) {
	u := strings.TrimRight(base, "/") + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	resp, err := http.Get(u)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("daemon %s: %s", path, string(b))
	}
	return b, nil
}

// daemonDelete performs a daemon DELETE and returns the body, erroring on non-200.
func daemonDelete(base, path string, q url.Values) ([]byte, error) {
	u := strings.TrimRight(base, "/") + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequest(http.MethodDelete, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("daemon %s: %s", path, string(b))
	}
	return b, nil
}

// daemonSearchPrint queries the daemon and prints ranked hits. ns is the project
// namespace, stripped from each hit's index tag for display.
func daemonSearchPrint(base, query, index, mode, path string, limit int, ns string) error {
	q := url.Values{"q": {query}, "n": {strconv.Itoa(limit)}}
	if mode != "" {
		q.Set("mode", mode)
	}
	if index != "" {
		q.Set("index", index)
	}
	if path != "" {
		q.Set("path", path)
	}
	b, err := daemonGet(base, "/search", q)
	if err != nil {
		return err
	}
	var resp struct {
		Hits []struct {
			Index   string   `json:"index"`
			DocID   string   `json:"doc_id"`
			Page    int      `json:"page"`
			Score   float64  `json:"score"`
			Snippet string   `json:"snippet"`
			Sim     *float64 `json:"similarity"`
			Matched []string `json:"matched_terms"`
			Terms   int      `json:"query_terms"`
			Origin  string   `json:"origin"`
			Caveat  string   `json:"caveat"`
		} `json:"hits"`
	}
	if err := json.Unmarshal(b, &resp); err != nil {
		return err
	}
	if len(resp.Hits) == 0 {
		fmt.Println("(no matches)")
		return nil
	}
	for i, h := range resp.Hits {
		loc := h.DocID
		if h.Page > 0 {
			loc = fmt.Sprintf("%s p%d", h.DocID, h.Page)
		}
		// The hit is on GENERATED text — a caption of the document, or its
		// type's schema filled out from it. Said here rather than left to the
		// page number, because there is no page and the text reads like the
		// document.
		switch {
		case h.Origin == "identity":
			loc += "  [what this document is — a description of it, not its words]"
		case h.Origin == "fields":
			loc += "  [fields READ OUT of this document — cite the document, not this]"
		case h.Caveat != "":
			loc += "  [" + h.Caveat + "]"
		}
		fmt.Printf("%d. [%.3f] (%s) %s%s\n   %s\n", i+1, h.Score, nsStrip(ns, h.Index), loc, hitMeasures(h.Sim, h.Matched, h.Terms), clip(oneLine(h.Snippet), 160))
	}
	return nil
}

// hitMeasures is the cosine and term coverage after a hit's location, so a
// weak hit reads as weak: "  sim 0.412 · 1/5 terms".
func hitMeasures(sim *float64, matched []string, terms int) string {
	var parts []string
	if sim != nil {
		parts = append(parts, fmt.Sprintf("sim %.3f", *sim))
	}
	if terms > 0 {
		parts = append(parts, fmt.Sprintf("%d/%d terms", len(matched), terms))
	}
	if len(parts) == 0 {
		return ""
	}
	return "  " + strings.Join(parts, " · ")
}

// daemonStatusPrint fetches + renders the daemon's status.
func daemonStatusPrint(base, index string) error {
	q := url.Values{}
	if index != "" {
		q.Set("index", index)
	}
	b, err := daemonGet(base, "/status", q)
	if err != nil {
		return err
	}
	var st raglit.Status
	if err := json.Unmarshal(b, &st); err != nil {
		return err
	}
	renderStatus(st)
	return nil
}

// daemonLiveStatusPrint prints the daemon's live status (GET /api/status) as
// JSON, as the daemon sent it. index "" is every index the token may read.
func daemonLiveStatusPrint(base, index string) error {
	q := url.Values{}
	if index != "" {
		q.Set("index", index)
	}
	b, err := daemonGet(base, "/api/status", q)
	if err != nil {
		return err
	}
	os.Stdout.Write(bytes.TrimRight(b, "\n"))
	fmt.Println()
	return nil
}
