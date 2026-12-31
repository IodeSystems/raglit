package main

// gat multi-protocol daemon (P2). The raglit daemon rebuilt on the huma+gwag/gat
// stack: every JSON operation is a gat.Register call, so it's served as REST +
// in-process GraphQL + gRPC off one port, with OpenAPI at /openapi.json. Handlers
// call the existing Store/Registry (the sqlc/metaquery migration of Store's guts
// is P3 — under this HTTP layer, no handler change). The HTML review UI and the
// binary page-image are plain chi routes (not JSON ops).
//
// Runs alongside the legacy stdlib `daemon`/`review` until it reaches parity;
// then those switch over. See docs/design/daemon-stack.md.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/iodesystems/gwag/v2/gw/gat"
	flag "github.com/spf13/pflag"

	"github.com/iodesystems/raglit"
)

func runHttpd(subcmd string, args []string) error {
	fs := flag.NewFlagSet("httpd", flag.ExitOnError)
	homeFlag := fs.String("home", "", "single-home index dir (back-compat; overrides --root)")
	rootFlag := fs.String("root", "", "scoped storage root (default $RAGLIT_ROOT or ~/.raglit); each index at <root>/indexes/<name>")
	lf := addLLMFlags(fs)
	addr := fs.String("addr", defaultDaemonAddr, "listen address(es), comma-separated; a bare `.N` matches this host's own interface ending .N (e.g. 127.0.0.1:7420,.76)")
	defLimit := fs.IntP("limit", "n", 8, "default search results")
	embed := fs.Bool("embed", false, "embed ingested fragments (enables vector search)")
	poolMaxBytes := fs.Int64("pool-max-bytes", 4<<30, "keep the shared pool under this many bytes, evicting oldest-accessed (0 = unlimited)")
	poolMax := fs.Int("pool-max", 0, "also cap the pool at N entries, LRU (0 = unlimited)")
	poolTTL := fs.Duration("pool-ttl", 0, "also evict pooled docs unused this long (0 = never — off so merges/retries keep reusing)")
	stop := fs.Bool("stop", false, "signal the running daemon (recorded in <root>/daemon.json) to shut down, then exit")
	restart := fs.Bool("restart", false, "stop the running daemon, then relaunch it detached with these flags (picks up a rebuilt binary), and exit")
	watchInterval := fs.Duration("watch-interval", 5*time.Second, "how often to re-scan watched projects for changes")
	codeSeg := fs.Bool("code-segmenter", false, "cut source files at declarations and Markdown at headings (config code_segmenter)")
	check := fs.Bool("check", false, "parse these flags and exit; nothing is started, nothing is opened")
	fs.Parse(args)
	lf.codeSegmenter = *codeSeg

	// --check: prove a set of daemon flags is valid without starting anything.
	//
	// This exists for `raglit service install`, which writes those flags into a
	// systemd unit. A unit whose ExecStart has a bad flag does not fail once —
	// it fails, gets restarted, and fails again, so a typo becomes a crash loop
	// instead of an error message. (That is not hypothetical: it took a sibling
	// service down for three minutes and 138 restarts.) Validating through the
	// REAL flag set, rather than a copy of it, is the only version that cannot
	// drift away from what the daemon actually accepts.
	if *check {
		return nil
	}

	// --stop / --restart: act on the daemon recorded under this root and return
	// (no server in THIS process — restart relaunches a detached one).
	if *stop || *restart {
		root := *rootFlag
		if root == "" {
			root = raglit.DefaultRoot()
		}
		// Refuse to step around a supervisor. --restart stops the daemon and
		// relaunches it DETACHED, so under a systemd unit it silently swaps a
		// supervised daemon for one systemd does not know about: the unit goes
		// inactive (a clean exit, so Restart=on-failure correctly does nothing)
		// and the replacement will not survive a reboot. That is the exact
		// problem `raglit service` exists to fix, undone by the command people
		// reach for after a rebuild.
		if st, ok := readDaemonState(root); ok && st != nil && st.Unit != "" {
			verb := "stop"
			if *restart {
				verb = "restart"
			}
			return fmt.Errorf("that daemon is supervised by %s — use `raglit service %s`\n"+
				"  (--%s would leave the service manager with nothing to supervise)", st.Unit, verb, verb)
		}
		if *stop {
			return stopDaemon(root)
		}
		return restartDaemon(root, subcmd, args, *addr)
	}

	// Port first: open every listener before any setup work — registry,
	// config, auth, handler. A port held by another process (the usual
	// second-daemon case) must fail at once, before setup pays for work
	// that will be thrown away, and before the daemon records state for
	// a daemon that never served. main() likewise skips the self-update
	// build for the daemon subcommand, so a held port costs no build
	// either. The listeners stay open for the life of the server; the
	// deferred close covers setup failing after the bind.
	binds, err := parseListenList(*addr, defaultDaemonPort)
	if err != nil {
		return err
	}
	lns, err := acquireListeners(binds)
	if err != nil {
		return err
	}
	defer func() {
		for _, ln := range lns {
			_ = ln.Close()
		}
	}()

	reg, cfgHome, err := openDaemonRegistry(*homeFlag, *rootFlag)
	if err != nil {
		return err
	}
	defer reg.Close()
	lf.resolve(cfgHome) // daemon config (endpoint + models) from the home / root
	// Embed automatically when the config has an embed model (so an auto-started
	// daemon supports vector/hybrid search); --embed with no model is an error.
	var emb *raglit.Embedder
	if *lf.embedModel != "" {
		emb = lf.embedder()
		reg.SetEmbedder(emb)
		// Per-index search embed model (indexes.<name>.embed_model): an index
		// that names its own model embeds its queries with it; one that does
		// not keeps emb, the project default, unchanged. Mirrors the ingest
		// path's resolution (buildWorker). Without this every index's search
		// query embeds with the single project-default model above.
		reg.SetEmbedderFor(lf.searchEmbedderFor(cfgHome))
	} else if *embed {
		return lf.requireEmbed()
	}
	// Optional figure IMAGE embedder (nomic-vision); nil → figures embed descriptions.
	if ie := buildImageEmbedder(cfgHome); ie != nil {
		reg.SetImageEmbedder(ie)
	}
	// What each ingested document IS (identity.go). Set on the REGISTRY as well
	// as on each worker's store, because /api/identify captions an already-
	// indexed corpus and runs on a store the ingest path may never have touched.
	reg.SetIdentifier(lf.identifier(cfgHome))
	// Shared document pool: ingest work (extract/OCR/segment/embed) is cached by
	// (recipe, file hash) under the daemon's storage root, so the same file — in
	// ANY index, or on a retry — is reused instead of reprocessed.
	pool, err := raglit.OpenPool(string(cfgHome))
	if err != nil {
		return err
	}
	defer pool.Close()

	// The ingest and caption queues (raglit.Runner). Two contexts so a stop can
	// drain: ctx ends the claiming and the background loops, work ends the
	// ingest jobs already running.
	runCfg, _, _ := raglit.LoadConfig(cfgHome)
	runner := &raglit.Runner{
		Stores: reg,
		NewWorker: func(st *raglit.Store) (*raglit.Worker, error) {
			return buildWorker(st, lf, cfgHome, pool), nil
		},
		Runners:       raglit.DefaultIngestRunners,
		IdentitySlots: runCfg.IdentitySlots,
		Notef:         daemonNotef,
	}
	ctx, work := runner.Start(context.Background())
	defer runner.CutOff()
	// Vectors from another embed model are dropped and rebuilt (reembed.go).
	// The queue owns the order and the progress/priority surface. The model is
	// resolved per index: an index with its own embed_model re-embeds with it
	// and only its own fragments; the rest keep the project default.
	reembedQueue = reembedBackfill(ctx, reg, lf.embedderForIndex(cfgHome))
	go backfillSourceStats(ctx, reg)
	go reapSessionBranches(ctx, reg, cfgHome)
	// Stay on the current source. Rebuilds immediately, then drains the queue
	// and re-execs into the new build.
	go daemonSelfUpdate(func() { runner.Drain(reexecGrace) })
	// `raglit service reload`: SIGHUP re-execs the daemon, under the same rule.
	go reloadOnHUP(func() { runner.Drain(reexecGrace) })
	// A release build: the daily signed-release check, under the same rule.
	go daemonReleaseUpdate(string(cfgHome), func() { runner.Drain(reexecGrace) })

	// Directory watching: keep opt-in projects (config watch:true) re-ingested on
	// change. Registrations persist under the daemon root and reload here.
	watch := newWatcher(reg, string(cfgHome), *watchInterval)
	watch.load()
	// The per-project quality log (F41): the watch registry is the daemon's only
	// project→home knowledge, so it owns the log writers. A project with the log
	// off (the default) gets no writer and nothing is ever written for it.
	watch.quality = newQualityLogRegistry()
	watch.quality.setHomeResolver(watch.ProjectHome)
	defer watch.quality.Close()
	migrateScopes(reg, watch.registered())
	// Shutdown order: the watcher's hub stops and waits for its watchers and
	// index runs before the registry closes (the deferred reg.Close runs after
	// this wait).
	watchCtx, stopWatch := context.WithCancel(ctx)
	watchDone := make(chan struct{})
	go func() { watch.run(watchCtx); close(watchDone) }()
	defer func() { stopWatch(); <-watchDone }()

	// Background pool GC: keep the pool within the (lax, size-based) budget hourly.
	gcPol := raglit.GCPolicy{MaxBytes: *poolMaxBytes, MaxEntries: *poolMax, MaxAgeUnused: *poolTTL}
	if gcPol.MaxBytes > 0 || gcPol.MaxEntries > 0 || gcPol.MaxAgeUnused > 0 {
		go func() {
			t := time.NewTicker(time.Hour)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					if n, err := pool.GC(gcPol); err == nil && n > 0 {
						fmt.Fprintf(os.Stderr, "raglit: pool GC evicted %d entr(ies)\n", n)
					}
				}
			}
		}()
	}

	// Auth BEFORE the handler is built: mountAttest picks each index's identity
	// from whether the ACL is on.
	cfg, _, err := raglit.LoadConfig(cfgHome)
	if err != nil {
		return err
	}
	// work, not ctx: HTTP goes on serving while the queue drains, and auth with it.
	authMW, tokenPath, err := daemonAuth(work, reg, cfg.Auth, string(cfgHome))
	if err != nil {
		return err
	}
	adminTokenPath = tokenPath
	handler, err := buildGatHandler(reg, lf, cfgHome, *defLimit, pool, gcPol, watch, ingestFragParams{Window: runCfg.FragWindow, Stride: runCfg.FragStride, Floor: runCfg.FragFloor, EmbedLimit: runCfg.EmbedLimitChars})
	if err != nil {
		return err
	}
	handler = withMCP(reg, *defLimit, handler, authMW)
	if cfg.Auth != nil && cfg.Auth.Issuer != "" {
		admin := cfg.Auth.Admin
		if admin == "" {
			admin = localAdmin + " (admin token only)"
		}
		fmt.Fprintf(os.Stderr, "raglit httpd: OIDC auth on (issuer %s, admin %s)\n  admin token: %s — `raglit service login-admin` signs in with it\n", cfg.Auth.Issuer, admin, tokenPath)
	} else {
		fmt.Fprintf(os.Stderr, "raglit httpd: admin-token auth (no OIDC issuer)\n  admin token: %s — clients on this machine read it; `raglit service login-admin` signs a browser in\n", tokenPath)
	}
	// Record runtime state so clients discover this daemon (even on a non-default
	// port) and `--stop` can signal it. Removed on clean shutdown.
	// Record the first bind rather than the raw list: daemon.json is what a
	// client DIALS, and a comma-separated list is not an address.
	removeState, err := writeDaemonState(string(cfgHome), binds[0])
	if err != nil {
		return err
	}
	defer removeState()

	// One handler, several listeners. A list rather than a single bind so the
	// daemon can be reachable from the machines that should reach it without
	// being reachable from everything else — see parseListenList.
	srv := &http.Server{Handler: handler}
	// Graceful shutdown on SIGINT/SIGTERM (what `--stop` sends) so the deferred
	// state removal + pool/registry closes run. The queue drains first while
	// HTTP still serves; a second signal cuts the running jobs off at once.
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sig
		fmt.Fprintf(os.Stderr, "raglit daemon: stopping — no new jobs; running jobs get %s (signal again to stop them now)\n", stopGrace)
		go func() {
			<-sig
			runner.CutOff()
		}()
		runner.Drain(stopGrace)
		sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer scancel()
		srv.Shutdown(sctx)
	}()

	fmt.Fprintf(os.Stderr, "raglit httpd (gat) storage %s\n", cfgHome)
	for _, b := range binds {
		fmt.Fprintf(os.Stderr, "  http://%s/   review UI · OpenAPI /openapi.json · GraphQL /graphql · review workbench /attest/<index>\n", b)
	}

	// The listeners were opened at the top of runHttpd, before setup, and
	// every one of them was opened before any is served here — so a partial
	// bind fails the whole start rather than leaving the daemon up on some
	// of the addresses it was told to hold. Coming up on the loopback while
	// silently failing to bind the VPN address is the failure that looks
	// like "it works here" for hours.
	errc := make(chan error, len(lns))
	for _, ln := range lns {
		go func(l net.Listener) { errc <- srv.Serve(l) }(ln)
	}
	if err := <-errc; err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}

// acquireListeners opens every listener in binds, all before any is served.
// A failure closes the ones already opened and reports a port-held failure
// when the address is in use, so a partial bind leaves nothing holding a
// port and the caller never runs setup for a daemon that cannot serve.
func acquireListeners(binds []string) ([]net.Listener, error) {
	var lns []net.Listener
	for _, b := range binds {
		ln, lerr := net.Listen("tcp", b)
		if lerr != nil {
			for _, open := range lns {
				_ = open.Close()
			}
			if errors.Is(lerr, syscall.EADDRINUSE) {
				return nil, fmt.Errorf("port held: listen %s: %w", b, lerr)
			}
			return nil, fmt.Errorf("listen %s: %w", b, lerr)
		}
		lns = append(lns, ln)
	}
	return lns, nil
}

// openDaemonRegistry opens the daemon's index registry: an explicit --home is the
// single-home layout (back-compat, e.g. a project .raglit/); otherwise scoped
// storage under --root (default DefaultRoot()), where each index is its own Home
// at <root>/indexes/<name>. Returns the registry plus the Home to read the
// daemon's own config (endpoint + models) from — the home, or <root>/config.json.
func openDaemonRegistry(homeFlag, rootFlag string) (*raglit.Registry, raglit.Home, error) {
	if homeFlag != "" {
		reg, err := raglit.OpenRegistry(raglit.Home(homeFlag))
		return reg, raglit.Home(homeFlag), err
	}
	root := rootFlag
	if root == "" {
		root = raglit.DefaultRoot()
	}
	reg, err := raglit.OpenScopedRegistry(root)
	return reg, raglit.Home(root), err
}

// buildGatHandler wires the chi router: humachi API + gat gateway (all JSON
// operations), then the two plain routes (HTML UI at /, binary page-image).
func buildGatHandler(reg *raglit.Registry, lf *llmFlags, home raglit.Home, defLimit int, pool *raglit.Pool, defGC raglit.GCPolicy, watch *watcher, fp ingestFragParams) (http.Handler, error) {
	router := chi.NewRouter()
	// Before any route: chi refuses middleware added after the first one.
	router.Use(docPathMiddleware(reg))
	api := humachi.New(router, schemaSchemeConfig(huma.DefaultConfig("raglit", version)))
	g, err := gat.New()
	if err != nil {
		return nil, err
	}

	op := func(id, method, path, summary string) huma.Operation {
		return huma.Operation{OperationID: id, Method: method, Path: path, Summary: summary}
	}
	gat.Register(api, g, op("health", http.MethodGet, "/api/health", "Liveness probe."), health)
	gat.Register(api, g, op("tools", http.MethodGet, "/api/tools", "External extractors as the DAEMON sees them (PATH included)."), toolsProbeOp(reg))
	gat.Register(api, g, op("setup", http.MethodGet, "/api/setup", "What raglit can do with the DAEMON's models and tools, and what would add more (doctor --json, the raglit/setup notification)."), setupOp(reg, home))
	gat.Register(api, g, op("pageLayout", http.MethodGet, "/api/page-layout", "One page's layout blocks, raw transcription and indexed text."), pageLayoutOp(reg))
	gat.Register(api, g, op("listIndexes", http.MethodGet, "/indexes", "List indexes with doc/fragment counts."), listIndexes(reg))
	gat.Register(api, g, op("status", http.MethodGet, "/status", "Index + ingest-queue status (aggregate or one index)."), statusOp(reg))
	gat.Register(api, g, op("liveStatus", http.MethodGet, "/api/status", "Live status per index the caller may read (state, queue, embed counters) and the daemon's version and embed backend."), liveStatusOp(reg, lf))
	gat.Register(api, g, op("getFields", http.MethodGet, "/api/fields", "One document's extracted fields — its document type's schema, filled out."), getFieldsOp(reg))
	gat.Register(api, g, op("listDocTypes", http.MethodGet, "/api/doc-types", "The index's registered document types: what a schemaed document of this corpus looks like."), listDocTypesOp(reg))
	gat.Register(api, g, op("listProjects", http.MethodGet, "/api/projects", "Indexes grouped by the project namespace they carry, with branch lineage and watch state."), listProjectsOp(reg, watch))
	gat.Register(api, g, op("emailThread", http.MethodGet, "/api/email", "A mail archive as a thread: messages, enclosure depth, every header, and its attachments."), emailThreadOp(reg))
	gat.Register(api, g, op("modelChannels", http.MethodGet, "/api/channels", "Per-model admission channels: the learned width, what is in flight, and how much backpressure taught it."), modelChannelsOp(lf))
	gat.Register(api, g, op("search", http.MethodGet, "/search", "Search index(es); RRF-merged, best first."), searchOp(reg, watch, defLimit))
	gat.Register(api, g, op("vectorStoreSearch", http.MethodPost, "/v1/vector_stores/{index}/search", "Search one vector store; read-only, results keyed by index."), vectorStoreSearchOp(reg, defLimit))
	gat.Register(api, g, op("vectorStoreFetch", http.MethodGet, "/v1/vector_stores/{index}/fetch", "Fetch one document from a vector store by id; read-only."), vectorStoreFetchOp(reg))
	gat.Register(api, g, op("searchFigures", http.MethodGet, "/search-figures", "Semantic search over figures (MCP search_figures)."), searchFiguresOp(reg, defLimit))
	gat.Register(api, g, op("ingest", http.MethodPost, "/ingest", "Queue targets for lazy ingestion."), ingestOp(reg, fp))
	gat.Register(api, g, op("syncProject", http.MethodPost, "/api/sync", "Bring a project's configured indexes in step with their roots: queue new and changed files, remove documents whose files are gone."), syncOp(reg))
	uploadOperation := op("upload", http.MethodPost, "/api/upload", "Ingest a document sent in the request (text or base64), stored in the index's own home.")
	uploadOperation.MaxBodyBytes = uploadMaxBytes
	gat.Register(api, g, uploadOperation, uploadOp(reg))
	registerCorpusRoutes(api, g, reg, lf, home)
	registerKeyRoutes(api, g, reg)
	gat.Register(api, g, op("listJobs", http.MethodGet, "/api/jobs", "List ingest jobs (all states) with stages + ETA."), listJobs(reg))
	gat.Register(api, g, op("listActivity", http.MethodGet, "/api/activity", "The merged activity feed: ingest_jobs and identity_jobs as one ordered timeline, filterable by kind and state."), listActivity(reg))
	gat.Register(api, g, op("retryJob", http.MethodPost, "/api/jobs/retry", "Requeue an errored/done job."), jobAction(reg, (*raglit.Store).RetryJob))
	gat.Register(api, g, op("cancelJob", http.MethodPost, "/api/jobs/cancel", "Cancel a pending job."), jobAction(reg, (*raglit.Store).CancelJob))
	gat.Register(api, g, op("forgetJob", http.MethodPost, "/api/jobs/forget", "Delete a terminal job row: that attempt is not coming back."), jobAction(reg, (*raglit.Store).ForgetJob))
	gat.Register(api, g, op("bulkRetryFailed", http.MethodPost, "/api/jobs/bulk-retry", "Requeue every failed job."), bulkJobAction(reg, (*raglit.Store).RetryFailedJobs))
	gat.Register(api, g, op("bulkDeleteDone", http.MethodPost, "/api/jobs/bulk-delete", "Delete every done job row, leaving indexed content untouched."), bulkJobAction(reg, (*raglit.Store).DeleteDoneJobs))
	gat.Register(api, g, op("listDocuments", http.MethodGet, "/api/documents", "List documents with fragment/page/engine counts."), documentsOp(reg))
	gat.Register(api, g, op("getDocReview", http.MethodGet, "/api/doc", "Per-page OCR review for a document."), docReviewOp(reg))
	gat.Register(api, g, op("reocr", http.MethodPost, "/api/reocr", "Re-run the OCR cascade on a saved page image."), reocrOp(reg, lf, home))
	gat.Register(api, g, op("findDocuments", http.MethodGet, "/api/find-documents", "Find documents by name substring (MCP list_documents)."), findDocumentsOp(reg))
	gat.Register(api, g, op("getDocument", http.MethodGet, "/api/get-document", "Get a document's indexed text (MCP get_document)."), getDocumentOp(reg, watch))
	gat.Register(api, g, op("cite", http.MethodPost, "/api/cite", "Record that the answer cited a document (quality log)."), citeOp(watch))
	gat.Register(api, g, op("ocr", http.MethodPost, "/api/ocr", "Extract a document (path or base64 data) to paged text (MCP ocr)."), ocrToolOp(reg, lf, home))
	gat.Register(api, g, op("getModelSettings", http.MethodGet, "/api/settings/models", "Model providers and the provider + model of each role. Admin only."), getModelSettingsOp(reg, home))
	gat.Register(api, g, op("saveModelSettings", http.MethodPut, "/api/settings/models", "Save providers and roles to config.json; the daemon reloads when idle. Admin only."), saveModelSettingsOp(reg, home))
	gat.Register(api, g, op("listProviderModels", http.MethodPost, "/api/settings/models/list", "List a provider's models, with what each accepts where the provider says. Admin only."), listModelsOp(reg, home))
	gat.Register(api, g, op("reembedImpact", http.MethodGet, "/api/settings/models/reembed-impact", "Indexes and fragments a change of embed model would re-embed. Admin only."), reembedImpactOp(reg))
	gat.Register(api, g, op("reembedProgress", http.MethodGet, "/api/reembed/progress", "The re-embed run: the index re-embedding now, its remaining fragment count, and the indexes waiting. Admin only."), reembedProgressOp(reg))
	gat.Register(api, g, op("reembedPriority", http.MethodPost, "/api/reembed/priority", "Move an index to the front of the re-embed queue. Admin only."), reembedPriorityOp(reg))
	gat.Register(api, g, op("listRelations", http.MethodGet, "/api/relations", "Rulings on which documents are copies or versions."), listRelationsFor(reg))
	gat.Register(api, g, op("listSlices", http.MethodGet, "/api/slices", "Declared sub-documents: page ranges of a bundle."), listSlicesFor(reg))
	gat.Register(api, g, op("correctPage", http.MethodPost, "/api/transcribe/correct", "Record a corrected reading for one page."), correctPageOp(reg))
	gat.Register(api, g, op("sketch", http.MethodPost, "/api/similar/build", "Build page sketches for near-duplicate detection."), sketchOp(reg))
	gat.Register(api, g, op("reread", http.MethodPost, "/api/reread", "Purge a document's cached page OCR and re-read it."), rereadOp(reg))
	gat.Register(api, g, op("enqueueIdentity", http.MethodPost, "/api/identify/queue", "Queue documents for captioning; the daemon drains them at the endpoint's concurrency."), enqueueIdentityOp(reg))
	gat.Register(api, g, op("identityJobs", http.MethodGet, "/api/identity-jobs", "The captioning queue: counts and rows."), identityJobsOp(reg))
	gat.Register(api, g, op("cancelIdentityJob", http.MethodPost, "/api/identity-jobs/cancel", "Cancel a pending identity (captioning) job."), jobAction(reg, (*raglit.Store).CancelIdentityJob))
	gat.Register(api, g, op("identify", http.MethodPost, "/api/identify", "Say what a document IS: generate a caption/summary/kind, or record a person's."), identifyOp(reg))
	gat.Register(api, g, op("pauseIndex", http.MethodPost, "/api/index/pause", "Pause or resume an index: a paused index runs no work; jobs queue and run on resume."), pauseOp(reg))
	gat.Register(api, g, op("scopeIndex", http.MethodPost, "/api/index/scope", "Set an index's scopes (the directories a search with no index named reads it from) and whether a global index is ambient."), scopeOp(reg))
	gat.Register(api, g, op("getIgnore", http.MethodGet, "/api/index/ignore", "An index's ignore patterns: paths they match are refused at enqueue."), getIgnoreOp(reg))
	gat.Register(api, g, op("putIgnore", http.MethodPut, "/api/index/ignore", "Replace an index's ignore and/or allow patterns. Indexed documents are untouched; purge removes them."), putIgnoreOp(reg))
	gat.Register(api, g, op("purgeIndex", http.MethodPost, "/api/index/purge", "Remove every document matching a glob, with its pending jobs; dry_run previews."), purgeOp(reg))
	gat.Register(api, g, op("pruneIndex", http.MethodPost, "/api/index/prune", "Remove every document whose source file is gone, grouped by deleted directory; dry_run previews."), pruneOp(reg))
	gat.Register(api, g, op("forget", http.MethodPost, "/api/forget", "Drop a document from the index (no grounds recorded; not a withdrawal)."), forgetOp(reg))
	gat.Register(api, g, op("withdraw", http.MethodPost, "/api/withdraw", "Rule a document out of the corpus, with grounds. Survives re-ingest."), withdrawOp(reg))
	gat.Register(api, g, op("restore", http.MethodPost, "/api/restore", "Return a withdrawn document to the corpus (does not re-index)."), restoreOp(reg))
	gat.Register(api, g, op("listWithdrawals", http.MethodGet, "/api/withdrawals", "Documents ruled out of the corpus, and why."), withdrawalsOp(reg))
	gat.Register(api, g, op("problems", http.MethodGet, "/api/problems", "What is wrong with an index: unsearchable documents, failed jobs, degraded reads."), problemsOp(reg, home))
	gat.Register(api, g, op("materializeSlices", http.MethodPost, "/api/slices/materialize", "Build child documents for declared slices."), materializeSlicesOp(reg))
	gat.Register(api, g, op("registerProject", http.MethodPost, "/api/projects/register", "Register-or-layer: the project's base (created public and empty when absent) and the caller's private layer over it."), registerProjectOp(reg))
	gat.Register(api, g, op("setVisibility", http.MethodPost, "/api/visibility", "Make an index the caller owns private or public."), setVisibilityOp(reg))
	gat.Register(api, g, op("transferOwner", http.MethodPost, "/api/owner", "Hand an index to another principal (current owner or admin)."), transferOwnerOp(reg))
	gat.Register(api, g, op("projectSavings", http.MethodGet, "/api/projects/savings", "What a maintained base would save a shared project: copies across layers and search fan-out."), savingsOp(reg))
	gat.Register(api, g, op("foldProject", http.MethodPost, "/api/projects/fold", "Maintainer run: fold the project's public layers into its base, deduplicated, with provenance."), foldOp(reg))
	gat.Register(api, g, op("lookupProject", http.MethodGet, "/api/projects/lookup", "A project id's base index and the layers the caller can read."), lookupProjectOp(reg))
	gat.Register(api, g, op("listBranches", http.MethodGet, "/api/branches", "List branches: lineage, age, last-access, local doc count."), listBranchesOp(reg))
	gat.Register(api, g, op("forkBranch", http.MethodPost, "/api/branches", "Fork a branch off a parent index (copy-on-write overlay)."), forkBranchOp(reg))
	gat.Register(api, g, op("deleteBranch", http.MethodDelete, "/api/branches", "Delete a branch (its storage); parent untouched."), deleteBranchOp(reg))
	gat.Register(api, g, op("branchDiff", http.MethodGet, "/api/branches/diff", "What a branch changed against its parent: added, changed, same-bytes copies, deleted."), branchDiffOp(reg))
	gat.Register(api, g, op("deleteIndex", http.MethodDelete, "/indexes", "Delete an index (its storage); the shared pool is untouched."), deleteIndexOp(reg, pool, watch))
	registerLifecycleOps(api, g, reg, pool, watch)
	if watch != nil {
		gat.Register(api, g, op("listWatches", http.MethodGet, "/api/watch", "List project homes watched for auto re-ingest."), listWatchesOp(reg, watch))
		gat.Register(api, g, op("addWatch", http.MethodPost, "/api/watch", "Register a project home for auto re-ingest on change."), addWatchOp(reg, watch))
		gat.Register(api, g, op("removeWatch", http.MethodDelete, "/api/watch", "Unregister a watched project home."), removeWatchOp(reg, watch))
	}
	if pool != nil {
		gat.Register(api, g, op("poolStats", http.MethodGet, "/api/pool", "Shared document-pool size (entries + files)."), poolStatsOp(reg, pool))
		gat.Register(api, g, op("poolGC", http.MethodPost, "/api/pool/gc", "Evict pooled docs to a budget (max_bytes / max_entries / max_age_hours), oldest-accessed first."), poolGCOp(reg, pool, defGC))
	}

	gat.Register(api, g, op("listNotes", http.MethodGet, "/api/notes", "What people have said about a document, oldest first."), listNotesOp(reg))
	gat.Register(api, g, op("addNote", http.MethodPost, "/api/notes", "Record what a person knows about a document, or about one of its pages."), addNoteOp(reg))
	gat.Register(api, g, op("deleteNote", http.MethodPost, "/api/notes/delete", "Remove a note."), deleteNoteOp(reg))

	gat.Register(api, g, op("docDetail", http.MethodGet, "/api/doc-detail", "Everything known about one document: pages, transcript, where else it is seen, and how far its review has got."), docDetailOp(reg))
	gat.Register(api, g, op("docRelations", http.MethodGet, "/api/doc-relations", "Relations and slices for one document: judgements that link it to other documents, and declared sub-documents."), docRelationsHandler(reg))
	gat.Register(api, g, op("attestWriteReadings", http.MethodPost, "/api/attest/readings", "Write readings across an index so its documents can be reviewed."), attestWriteReadingsOp(reg))

	// The review workbench, per index. Registered BEFORE RegisterHuma so its
	// operations land in the same OpenAPI document as everything else — which is
	// the property attest's Register was written for.
	if err := mountAttest(router, api, reg); err != nil {
		return nil, err
	}

	if err := gat.RegisterHuma(api, g, ""); err != nil {
		return nil, err
	}
	relativeSchemaExamples(api.OpenAPI())

	// Plain routes (not JSON operations): the review SPA + the binary page image.
	// Served directly on the router alongside the gat-mounted ops.
	//
	// The SPA is registered as the router's NotFound rather than at "/", because
	// its routes are real paths (/i/<index>/d/<path>/pages) and every one of them
	// is an unknown URL as far as chi is concerned. webui.go's deny-list is what
	// keeps that from swallowing the API — read the comment there before widening
	// it.
	spa, err := spaHandler()
	if err != nil {
		return nil, err
	}
	router.NotFound(spa.ServeHTTP)
	router.Get("/", spa.ServeHTTP)
	router.Get("/api/page-image", func(w http.ResponseWriter, r *http.Request) {
		st, err := reg.Read(r.Context(), r.URL.Query().Get("index"))
		if err != nil {
			http.Error(w, "no such index", http.StatusNotFound)
			return
		}
		img, err := st.PageImagePath(r.URL.Query().Get("path"), queryInt(r, "page", 0))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if !st.ServesPageImage(img) {
			http.NotFound(w, r)
			return
		}
		http.ServeFile(w, r, img)
	})
	router.Get("/api/original", originalHandler(reg))
	return router, nil
}

// ── operations ─────────────────────────────────────────────────────────

// healthOut answers liveness, and identifies the build answering it.
//
// The build fields ride along on the probe every client already makes before it
// routes anything, so detecting a client/daemon mismatch costs no extra round
// trip. They are additive and optional: an older client ignores them, and a
// newer client treats their absence as "unknown" and stays quiet rather than
// guessing which side is older.
type healthOut struct {
	Body struct {
		Status string `json:"status"`
		// Revision is the daemon's vcs.revision, "" if the binary is unstamped.
		Revision string `json:"revision,omitempty"`
		// BuildTime is the daemon's vcs.time (RFC3339), the field that orders
		// two builds. "" if unstamped.
		BuildTime string `json:"build_time,omitempty"`
		// Modified reports a daemon built from a tree with uncommitted edits,
		// whose commit time therefore understates what it contains.
		Modified bool `json:"modified,omitempty"`
		// ExeHash is the sha256 of the running daemon binary — the only field
		// that can prove a client and this daemon are the SAME build when both
		// were built from dirty trees, which is the ordinary state during
		// development and the case commit metadata gets wrong.
		ExeHash string `json:"exe_hash,omitempty"`
		// Auth is always true: the daemon is never open. AdminToken is where
		// its admin token is, so `raglit service login-admin` and local
		// clients ask rather than recompute it.
		Auth       bool   `json:"auth"`
		AdminToken string `json:"admin_token,omitempty"`
	}
}

// adminTokenPath is the running daemon's admin token file.
// Set once at startup, before the listeners open.
var adminTokenPath string

// reembedQueue is this daemon's re-embed queue, owned by the backfill goroutine
// and read/reordered by the progress and priority handlers. Nil when no embed
// model is configured (nothing is re-embedding).
var reembedQueue *raglit.ReembedQueue

// toolsOut is the daemon's OWN view of the external extractors.
//
// This endpoint exists because `raglit doctor` used to probe the shell it was
// typed in, which is not the process that runs pandoc. See raglit.ProbeTools.
type toolsOut struct {
	Body struct {
		Who string         `json:"who"`
		Env raglit.ToolEnv `json:"env"`
		PID int            `json:"pid"`
	}
}

// toolsProbeOp reports the daemon's environment, which is host detail: admin
// only when auth is on.
func toolsProbeOp(reg *raglit.Registry) func(context.Context, *struct{}) (*toolsOut, error) {
	return func(ctx context.Context, in *struct{}) (*toolsOut, error) {
		if err := requireAdmin(ctx, reg); err != nil {
			return nil, err
		}
		return toolsProbe(ctx, in)
	}
}

func toolsProbe(_ context.Context, _ *struct{}) (*toolsOut, error) {
	out := &toolsOut{}
	out.Body.PID = os.Getpid()
	out.Body.Who = fmt.Sprintf("daemon (pid %d)", out.Body.PID)
	env := raglit.ProbeTools()
	env.Who = out.Body.Who
	out.Body.Env = env
	return out, nil
}

func health(_ context.Context, _ *struct{}) (*healthOut, error) {
	out := &healthOut{}
	out.Body.Status = "ok"
	out.Body.Revision = thisBuild.Revision
	if !thisBuild.Time.IsZero() {
		out.Body.BuildTime = thisBuild.Time.UTC().Format(time.RFC3339)
	}
	out.Body.Modified = thisBuild.Modified
	// Computed at most once per daemon, on the first probe that asks.
	out.Body.ExeHash = exeHash()
	out.Body.Auth, out.Body.AdminToken = adminTokenPath != "", adminTokenPath
	return out, nil
}

type idxRow struct {
	Name      string `json:"name"`
	Documents int    `json:"documents"`
	Fragments int    `json:"fragments"`
	// Root is the directory every corpus document of the index lies under
	// (docroot.go). Display paths are relative to it; empty for an index with
	// no corpus documents.
	Root string `json:"root,omitempty"`
	// What the index HOLDS, so choosing between several does not require
	// searching each one to find out. Counted, except About — see IndexDigest.
	About      string            `json:"about,omitempty"`
	AboutStale bool              `json:"about_stale,omitempty"`
	Kinds      []raglit.TagCount `json:"kinds,omitempty"`
	Content    []raglit.TagCount `json:"content,omitempty"`
	Roles      []raglit.TagCount `json:"roles,omitempty"`
	// Meaning is whether search by meaning (vec, hybrid) can run here: the
	// daemon has an embedding model. False → offer exact-word search only.
	Meaning bool `json:"meaning"`
	// Paused: the index runs no work; jobs queue and run on resume.
	Paused bool `json:"paused,omitempty"`
	// Scopes: the directories a search with no index named reads this index
	// from. Empty: global, read by every search when Ambient, else only when
	// named. See raglit/indexscope.go.
	Scopes  []string `json:"scopes"`
	Ambient bool     `json:"ambient,omitempty"`
	// Prunable: documents whose source file is gone (raglit/prune.go). Out of
	// search already; POST /api/index/prune removes them. Up to a minute stale.
	Prunable int `json:"prunable,omitempty"`
	// Bytes: on-disk size of the index directory (IndexMeta.Bytes).
	Bytes int64 `json:"bytes,omitempty"`
	// Types: the index's registered document types and how many documents
	// resolved as each (IndexDigest.Types). The "What it holds" panel shows
	// these alongside kinds, content, and roles.
	Types []raglit.FieldsCoverage `json:"types,omitempty"`
}
type listIndexesOut struct {
	Body struct {
		Indexes []idxRow `json:"indexes"`
	}
}

func listIndexes(reg *raglit.Registry) func(context.Context, *struct{}) (*listIndexesOut, error) {
	return func(ctx context.Context, _ *struct{}) (*listIndexesOut, error) {
		out := &listIndexesOut{}
		out.Body.Indexes = []idxRow{}
		for _, name := range reg.Names() {
			st, err := reg.Read(ctx, name)
			if err != nil {
				continue
			}
			s, _ := st.IndexStatus()
			row := idxRow{Name: name, Documents: s.Documents, Fragments: s.Fragments, Meaning: st.CanSearchByMeaning(), Paused: st.Paused(), Prunable: s.Prunable}
			row.Root, _ = indexRoot(st)
			row.Scopes, _ = st.Scopes()
			row.Ambient = st.Ambient()
			if d, err := st.IndexDigest(); err == nil {
				row.About, row.AboutStale = d.About, d.AboutStale
				row.Kinds, row.Content, row.Roles = d.Kinds, d.Content, d.Roles
				row.Types = d.Types
			}
			if m, ok := reg.Meta(name); ok {
				row.Bytes = m.Bytes
			}
			out.Body.Indexes = append(out.Body.Indexes, row)
		}
		return out, nil
	}
}

type getFieldsIn struct {
	Index string `query:"index" doc:"index name (default: the default index)"`
	Path  string `query:"path" doc:"document path, or a unique filename substring"`
}
type getFieldsOut struct {
	Body fieldsBody
}

// fieldsBody spells raglit.DocFields' fields out rather than embedding it:
// DocFields has methods, and huma cannot add the `$schema` link to a struct
// that embeds a type with methods anywhere but first (reflect.StructOf), so the
// embedded form logged a warning at startup and answered without the link. The
// JSON is the same.
type fieldsBody struct {
	Index    string          `json:"index"`
	Path     string          `json:"path"`
	Type     string          `json:"type"`
	Fields   json.RawMessage `json:"fields"`
	Source   string          `json:"source,omitempty"`
	Model    string          `json:"model,omitempty"`
	At       int64           `json:"at,omitempty"`
	TextHash string          `json:"text_hash,omitempty"`
	TypeHash string          `json:"type_hash,omitempty"`
}

func getFieldsOp(reg *raglit.Registry) func(context.Context, *getFieldsIn) (*getFieldsOut, error) {
	return func(ctx context.Context, in *getFieldsIn) (*getFieldsOut, error) {
		st, err := readIdx(ctx, reg, in.Index)
		if err != nil {
			return nil, err
		}
		ms, err := st.MatchDocuments(in.Path)
		if err != nil {
			return nil, huma.Error500InternalServerError("resolve", err)
		}
		switch {
		case len(ms) == 0:
			return nil, huma.Error404NotFound(fmt.Sprintf("no document matches %q", in.Path))
		case len(ms) > 1:
			return nil, huma.Error400BadRequest(fmt.Sprintf("%q matches %d documents", in.Path, len(ms)))
		}
		f, err := st.DocumentFields(ms[0].Path)
		if err != nil {
			return nil, huma.Error500InternalServerError("fields", err)
		}
		out := &getFieldsOut{}
		out.Body = fieldsBody{Index: in.Index, Path: ms[0].Path, Type: f.Type, Fields: f.Fields,
			Source: f.Source, Model: f.Model, At: f.At, TextHash: f.TextHash, TypeHash: f.TypeHash}
		return out, nil
	}
}

type listDocTypesIn struct {
	Index string `query:"index" doc:"index name (default: the default index)"`
}
type listDocTypesOut struct {
	Body struct {
		Types    []raglit.DocType        `json:"types"`
		Coverage []raglit.FieldsCoverage `json:"coverage,omitempty"`
		// UntypedCaptioned is the unresolved-type backlog: documents captioned by
		// the machine that carry no registered doc_type, as one total. It is a
		// count, not a coverage row, so it cannot be mistaken for a per-type
		// resolved count.
		UntypedCaptioned int `json:"unresolved_type_backlog"`
	}
}

func listDocTypesOp(reg *raglit.Registry) func(context.Context, *listDocTypesIn) (*listDocTypesOut, error) {
	return func(ctx context.Context, in *listDocTypesIn) (*listDocTypesOut, error) {
		st, err := readIdx(ctx, reg, in.Index)
		if err != nil {
			return nil, err
		}
		types, err := st.DocTypes()
		if err != nil {
			return nil, huma.Error500InternalServerError("doc types", err)
		}
		cov, err := st.FieldsCoverage()
		if err != nil {
			return nil, huma.Error500InternalServerError("coverage", err)
		}
		backlog, err := st.UntypedCaptionedCount()
		if err != nil {
			return nil, huma.Error500InternalServerError("unresolved type backlog", err)
		}
		out := &listDocTypesOut{}
		out.Body.Types, out.Body.Coverage = types, cov
		out.Body.UntypedCaptioned = backlog
		if out.Body.Types == nil {
			out.Body.Types = []raglit.DocType{}
		}
		return out, nil
	}
}

type statusIn struct {
	Index string `query:"index"`
}
type statusOut struct {
	Body raglit.Status
}

func statusOp(reg *raglit.Registry) func(context.Context, *statusIn) (*statusOut, error) {
	return func(ctx context.Context, in *statusIn) (*statusOut, error) {
		return &statusOut{Body: aggregateStatus(reg, reg.Readable(ctx, selectIndexes(ctx, reg, in.Index)))}, nil
	}
}

type hitRow struct {
	Index   string  `json:"index"`
	DocID   string  `json:"doc_id"`
	Title   string  `json:"title"`
	Page    int     `json:"page"`
	Score   float64 `json:"score"`
	Snippet string  `json:"snippet"`
	// Origin marks a hit on the document's GENERATED caption/summary rather than
	// on the document (identity.go): findable by it, not quotable from it.
	Origin string `json:"origin,omitempty"`
	// Caveat is the one line to render beside the excerpt when this text cannot
	// be read as the record — a model's description, or a read nobody measured.
	// Empty for an ordinary transcription. See raglit.HitTrust.
	Caveat string           `json:"caveat,omitempty"`
	Trust  *raglit.HitTrust `json:"trust,omitempty"`
	// Refs are the cited source passages for an origin='question' hit: all of
	// them, with quotes — Caveat names only the first and counts the rest.
	// Nil for every other hit.
	Refs []raglit.QuestionRef `json:"refs,omitempty"`
	// Rel is the document's display path, relative to Root (docroot.go), and
	// what every document endpoint accepts back. DocID stays the indexed path.
	Rel  string `json:"rel"`
	Root string `json:"root,omitempty"`
	// Name and Kind are what the document IS (identity.go): its generated or
	// corrected caption, and its kind. Empty when nobody has said.
	Name       string `json:"name,omitempty"`
	Kind       string `json:"kind,omitempty"`
	NameSource string `json:"name_source,omitempty"` // machine | person
	NameModel  string `json:"name_model,omitempty"`
	// Summary is set on an identity hit (origin "identity"): the generated
	// summary alone, for a UI that already shows the name, kind and the
	// AI-summary label. Snippet keeps the labelled text agents read.
	Summary string `json:"summary,omitempty"`
	// Similarity is the raw cosine for a hit the vector side ranked; Score in
	// hybrid is a fused rank, not comparable to a fixed threshold.
	Similarity *float64 `json:"similarity,omitempty"`
	// MatchedTerms and QueryTerms are the bm25 term coverage: which of the
	// query's QueryTerms (stopwords out) the fragment contains.
	MatchedTerms []string `json:"matched_terms"`
	QueryTerms   int      `json:"query_terms"`
}
type searchIn struct {
	Query    string `query:"q"`
	Index    string `query:"index"`
	Mode     string `query:"mode" doc:"bm25 | vec | hybrid; empty: hybrid on an index with embeddings, else bm25"`
	Path     string `query:"path"`
	Limit    int    `query:"n"`
	Siblings string `query:"siblings" doc:"a branch also searches its readable sibling branches; \"false\" to search the branch alone"`
	// Facet selection from the UI rail: one value per facet, folded into the
	// SearchFilter that scopes the search BEFORE the page limit, so selecting a
	// value narrows both the hits and the other facets' counts (which the server
	// computes over the full matching set under the active filter).
	FKind    string `query:"fkind" doc:"keep documents of this gen_kind"`
	FRole    string `query:"frole" doc:"keep documents carrying this role tag"`
	FContent string `query:"fcontent" doc:"keep documents carrying this content tag"`
	FType    string `query:"ftype" doc:"keep documents of this gen_doc_type"`
	FOrigin  string `query:"forigin" doc:"keep documents with a fragment of this origin"`
	// Session joins a search to the fetches and citations that follow it in the
	// quality log: the caller (an agent's dun session) names itself and the log
	// can later say which hit was fetched, cited, or never touched.
	Session string `query:"session"`
	// TriggerStep records what caused this search to surface documents:
	// "prompt" (the user's prompt triggered it) or "tool_use" (the agent
	// chose to call the search tool). Empty means the caller did not name it.
	TriggerStep string `query:"trigger_step"`
}
type searchOut struct {
	Body struct {
		Hits []hitRow `json:"hits"`
		// Results is the convention shape (id/title/url) next to Hits, built
		// from the same merged hits in the same order. Hits stays the full
		// raglit row; Results is what a search+fetch-convention client reads.
		Results []searchResult `json:"results"`
		// Covers is what the searched indexes DO hold, present only when the
		// search found nothing. See the same block in serve.go: an empty result
		// is indistinguishable from a badly phrased query, and an agent that
		// cannot tell the difference rephrases and asks again.
		Covers []raglit.IndexDigest `json:"covers,omitempty"`
		// Searched is every index this search read, after wildcards, access
		// and sibling branches were applied: what "results from N indexes"
		// counts. Skipped is the indexes in scope that sat out a meaning
		// search because they have no embedding model.
		Searched []string `json:"searched"`
		Skipped  []string `json:"skipped,omitempty"`
		// Facets are the per-facet-value counts over the FULL set the search
		// would rank, not the truncated page returned here — the server-side
		// number a UI rail shows, so a truncated page cannot under-count. In
		// bm25 that is the whole FTS matching set; in vec/hybrid it is the
		// candidate pool the mode itself ranks before the page limit (the
		// limit*4 pool hybrid over-fetches by), with hybrid's bm25 side still
		// over its full FTS set. Empty (omitted) when no index was searched
		// or none of the matching documents carries a facet value.
		Facets []raglit.Facet `json:"facets,omitempty"`
	}
}

// searchHitRow renders one merged hit as the wire row. Refs travels with
// the hit so a question hit's citations (all of them, with quotes) survive
// serialisation; Caveat alone names only the first.
func searchHitRow(ih indexedHit) hitRow {
	h := ih.hit
	title := h.Title
	if title == "" {
		title = h.Path
	}
	return hitRow{
		Index: ih.index, DocID: h.Path, Title: title, Page: h.Page,
		Score: h.Score, Snippet: clip(oneLine(h.Text), 300), Origin: h.Origin,
		Caveat: h.Caveat(), Trust: h.Trust, Rel: h.Path, Refs: h.Refs,
		Similarity: h.Similarity, MatchedTerms: h.Matched, QueryTerms: h.QueryTerms,
	}
}

// searchResult is the conventional search result: id, title, url. The id
// names the index and the root-relative document path, so a fetch can be
// addressed without the caller knowing which index held the hit. Score is
// preserved per-mode — a hybrid fused rank is not a 0-1 probability, and
// normalising it here would make two modes' scores look comparable when
// they are not. Caveat/trust/origin survive in Metadata, or a model's
// reading would be presented as the record.
type searchResult struct {
	ID       string               `json:"id"`
	Title    string               `json:"title"`
	URL      string               `json:"url"`
	Score    float64              `json:"score"`
	Snippet  string               `json:"snippet,omitempty"`
	Metadata searchResultMetadata `json:"metadata"`
}

type searchResultMetadata struct {
	Index      string           `json:"index"`
	DocID      string           `json:"doc_id"`
	Rel        string           `json:"rel,omitempty"`
	Root       string           `json:"root,omitempty"`
	Page       int              `json:"page,omitempty"`
	Origin     string           `json:"origin,omitempty"`
	Caveat     string           `json:"caveat,omitempty"`
	Trust      *raglit.HitTrust `json:"trust,omitempty"`
	Name       string           `json:"name,omitempty"`
	Kind       string           `json:"kind,omitempty"`
	Similarity *float64         `json:"similarity,omitempty"`
}

func searchResultFromRow(row hitRow) searchResult {
	id := row.Index + ":" + row.Rel
	if row.Rel == "" {
		id = row.Index + ":" + row.DocID
	}
	return searchResult{
		ID: id, Title: row.Title,
		URL:   "/api/get-document?index=" + url.QueryEscape(row.Index) + "&path=" + url.QueryEscape(row.DocID),
		Score: row.Score, Snippet: row.Snippet,
		Metadata: searchResultMetadata{
			Index: row.Index, DocID: row.DocID, Rel: row.Rel, Root: row.Root,
			Page: row.Page, Origin: row.Origin, Caveat: row.Caveat, Trust: row.Trust,
			Name: row.Name, Kind: row.Kind, Similarity: row.Similarity,
		},
	}
}

// enrichHitRows renders merged hits as the full hitRow and the convention
// searchResult, in the same order, enriching each with its document's
// display path and identity once per index/document. Pure reads.
func enrichHitRows(ctx context.Context, reg *raglit.Registry, merged []indexedHit) ([]hitRow, []searchResult) {
	hits := make([]hitRow, 0, len(merged))
	results := make([]searchResult, 0, len(merged))
	// Per index and per document, once: a page of hits is mostly a few
	// documents several times over.
	views := map[string]*docView{}
	idents := map[string]raglit.DocIdentity{}
	for _, ih := range merged {
		row := searchHitRow(ih)
		h := ih.hit
		if st, err := reg.Read(ctx, ih.index); err == nil {
			v, ok := views[ih.index]
			if !ok {
				if vv, verr := indexView(st); verr == nil {
					v = &vv
				}
				views[ih.index] = v
			}
			if v != nil {
				row.Rel, row.Root = v.rel(h.Path), v.Root
			}
			key := ih.index + "\x00" + h.Path
			id, seen := idents[key]
			if !seen {
				id, _ = st.DocumentIdentity(h.Path)
				idents[key] = id
			}
			row.Name, row.Kind, row.NameSource, row.NameModel = id.Name, id.Kind, id.Source, id.Model
			if h.Origin == "identity" && id.Summary != "" {
				row.Summary = clip(oneLine(id.Summary), 300)
			}
		}
		hits = append(hits, row)
		results = append(results, searchResultFromRow(row))
	}
	return hits, results
}

func searchOp(reg *raglit.Registry, watch *watcher, defLimit int) func(context.Context, *searchIn) (*searchOut, error) {
	return func(ctx context.Context, in *searchIn) (*searchOut, error) {
		if in.Query == "" {
			return nil, huma.Error400BadRequest("q is required")
		}
		limit := in.Limit
		if limit <= 0 {
			limit = defLimit
		}
		if missing := missingNamed(ctx, reg, in.Index); len(missing) > 0 {
			return nil, missingIndexError(missing)
		}
		lists := map[string][]raglit.Hit{}
		plan := planSearch(ctx, reg, in.Index, siblingsOn(in.Siblings))
		byMeaning := in.Mode == "vec" || in.Mode == "hybrid"
		meaningful := 0
		searched, skipped := []string{}, []string(nil)
		// Facets summed across every searched index, by (key, value). Each
		// index's counts are over its own full matching set, so a corpus split
		// across indexes reports the total: the count a facet value has across
		// the whole search, not the max of the indexes' halves.
		facetSum := map[string]int{}
		for _, name := range plan.names {
			st, err := reg.Read(ctx, name)
			if err != nil {
				continue
			}
			// An index without an embedder cannot answer a meaning search; it
			// sits out rather than failing the whole search.
			if byMeaning && !st.CanSearchByMeaning() {
				skipped = append(skipped, name)
				continue
			}
			meaningful++
			searched = append(searched, name)
			// The active filter: path scope plus the facet selection from the UI
			// rail. Both the hits path and the facet counts run under it, so a
			// selected value narrows the hits AND the other facets' counts come
			// back computed over the full set the value was counted from.
			flt := raglit.SearchFilter{
				PathPrefix: in.Path,
				Kind:       in.FKind,
				DocType:    in.FType,
				Origin:     in.FOrigin,
				RoleTag:    in.FRole,
				ContentTag: in.FContent,
			}
			var hits []raglit.Hit
			mode := searchMode(st, in.Mode)
			if plan.own[name] {
				hits, err = st.SearchOwnLayerFiltered(ctx, in.Query, mode, flt, limit*2)
			} else {
				hits, err = searchByFilter(ctx, st, in.Query, mode, flt, limit*2)
			}
			if err != nil {
				return nil, huma.Error500InternalServerError("search", err)
			}
			lists[name] = hits
			// Facets over the same set the search ranks, in the same mode and
			// filter scope: bm25 over its full FTS set, vec/hybrid over the
			// candidate pool the mode itself ranks. The page limit is what the
			// pool is relative to. Facet counting is a read of the same index
			// the search just ran on; a failure here would make the whole
			// search return nothing for a missing facet count, so it is
			// tolerated — the facets come back absent and the hits stand.
			var fs []raglit.Facet
			if plan.own[name] {
				fs, _ = st.FacetCountsOwnLayer(ctx, in.Query, mode, in.Path, flt, limit)
			} else {
				fs, _ = st.FacetCountsMode(ctx, in.Query, flt, mode, limit)
			}
			if len(fs) > 0 {
				facetSum = mergeFacetSum(facetSum, fs)
			}
		}
		if byMeaning && meaningful == 0 && len(plan.names) > 0 {
			return nil, huma.Error400BadRequest("search by meaning is not set up here (no embedding model); use exact-word search")
		}
		out := &searchOut{}
		out.Body.Searched, out.Body.Skipped = searched, skipped
		out.Body.Facets = facetSumList(facetSum)
		merged := rrfMerge(lists, limit)
		out.Body.Hits, out.Body.Results = enrichHitRows(ctx, reg, merged)
		if len(out.Body.Hits) == 0 {
			out.Body.Covers = coversFor(reg, plan.names, in.Path)
		}
		// Quality log (F41): the merged hits, in the order the caller sees them,
		// for the project that owns the first searched index. Off by default.
		var logHits []raglit.Hit
		for _, ih := range merged {
			logHits = append(logHits, ih.hit)
		}
		recordSearch(watch, ctx, "", in.Query, in.Mode, in.Index, in.Session, logHits, searched)
		// The search surfaces documents to the caller: record the surfacing
		// event with the trigger step (prompt / tool_use) so the quality log
		// can say what caused the documents to appear.
		recordSurface(watch, ctx, "", in.TriggerStep, in.Mode, in.Index, in.Session, logHits, searched)
		return out, nil
	}
}

// vectorStoreSearchIn is POST /v1/vector_stores/{index}/search: one store,
// one query. Read-only — it only reads the index, like /search.
type vectorStoreSearchIn struct {
	Index string `path:"index"`
	Body  struct {
		Query         string `json:"query,omitempty"`
		Q             string `json:"q,omitempty"` // alias for query
		Limit         int    `json:"n,omitempty"`
		MaxNumResults int    `json:"max_num_results,omitempty"`
		Mode          string `json:"mode,omitempty" doc:"bm25 | vec | hybrid; empty: hybrid on an index with embeddings, else bm25"`
		Path          string `json:"path,omitempty"`
	}
}

type vectorStoreSearchOut struct {
	Body struct {
		// Index is the store searched: results are keyed by it, and every
		// result's id and metadata carry it too.
		Index    string         `json:"index"`
		Results  []searchResult `json:"results"`
		Hits     []hitRow       `json:"hits"`
		Searched []string       `json:"searched"`
	}
}

func vectorStoreSearchOp(reg *raglit.Registry, defLimit int) func(context.Context, *vectorStoreSearchIn) (*vectorStoreSearchOut, error) {
	return func(ctx context.Context, in *vectorStoreSearchIn) (*vectorStoreSearchOut, error) {
		query := in.Body.Query
		if query == "" {
			query = in.Body.Q
		}
		if query == "" {
			return nil, huma.Error400BadRequest("query is required")
		}
		limit := in.Body.Limit
		if limit <= 0 {
			limit = in.Body.MaxNumResults
		}
		if limit <= 0 {
			limit = defLimit
		}
		if missing := missingNamed(ctx, reg, in.Index); len(missing) > 0 {
			return nil, missingIndexError(missing)
		}
		// A named store that does not exist is a 404, not an empty result:
		// unlike /search (which opens an unknown name empty), this endpoint
		// must not create an index as a side effect of a read.
		if resolved := uniqueLocal(reg.Names(), strings.TrimSpace(in.Index)); !slices.Contains(reg.Names(), resolved) {
			return nil, huma.Error404NotFound(fmt.Sprintf("no index %q", in.Index))
		}
		// One store only: no sibling fan-out. A branch index still reads
		// through its parent overlay inside the store itself.
		plan := planSearch(ctx, reg, in.Index, false)
		byMeaning := in.Body.Mode == "vec" || in.Body.Mode == "hybrid"
		meaningful := 0
		searched := []string{}
		lists := map[string][]raglit.Hit{}
		for _, name := range plan.names {
			st, err := reg.Read(ctx, name)
			if err != nil {
				continue
			}
			if byMeaning && !st.CanSearchByMeaning() {
				continue
			}
			meaningful++
			searched = append(searched, name)
			flt := raglit.SearchFilter{PathPrefix: in.Body.Path}
			var hits []raglit.Hit
			mode := searchMode(st, in.Body.Mode)
			if plan.own[name] {
				hits, err = st.SearchOwnLayerFiltered(ctx, query, mode, flt, limit)
			} else {
				hits, err = searchByFilter(ctx, st, query, mode, flt, limit)
			}
			if err != nil {
				return nil, huma.Error500InternalServerError("search", err)
			}
			lists[name] = hits
		}
		if byMeaning && meaningful == 0 && len(plan.names) > 0 {
			return nil, huma.Error400BadRequest("search by meaning is not set up here (no embedding model); use exact-word search")
		}
		out := &vectorStoreSearchOut{}
		out.Body.Index = in.Index
		out.Body.Searched = searched
		out.Body.Hits, out.Body.Results = enrichHitRows(ctx, reg, rrfMerge(lists, limit))
		return out, nil
	}
}

// vectorStoreFetchIn is GET /v1/vector_stores/{index}/fetch?id=<doc_id>:
// the fetch half of the search+fetch convention. Read-only — it opens the
// store with reg.Read (never creating it) and reassembles the document's
// indexed text; it writes nothing, not even the quality log that
// getDocumentOp records.
type vectorStoreFetchIn struct {
	Index string `path:"index"`
	ID    string `query:"id"`
	Path  string `query:"path"` // alias for id
}

type vectorStoreFetchOut struct {
	Body struct {
		ID       string `json:"id"`
		Title    string `json:"title"`
		Text     string `json:"text"`
		URL      string `json:"url"`
		Metadata struct {
			Index     string `json:"index"`
			DocID     string `json:"doc_id"`
			Rel       string `json:"rel,omitempty"`
			Pages     int    `json:"pages"`
			Truncated bool   `json:"truncated,omitempty"`
		} `json:"metadata"`
	}
}

func vectorStoreFetchOp(reg *raglit.Registry) func(context.Context, *vectorStoreFetchIn) (*vectorStoreFetchOut, error) {
	return func(ctx context.Context, in *vectorStoreFetchIn) (*vectorStoreFetchOut, error) {
		id := in.ID
		if id == "" {
			id = in.Path
		}
		if id == "" {
			return nil, huma.Error400BadRequest("id is required")
		}
		st, err := readIdx(ctx, reg, in.Index)
		if err != nil {
			return nil, err
		}
		ms, err := st.MatchDocuments(id)
		if err != nil {
			return nil, huma.Error500InternalServerError("resolve", err)
		}
		if len(ms) == 0 {
			return nil, huma.Error404NotFound(fmt.Sprintf("no document matches %q", id))
		}
		if len(ms) > 1 {
			return nil, huma.Error409Conflict(fmt.Sprintf("%q is ambiguous — matches %d documents", id, len(ms)))
		}
		content, err := st.DocText(ms[0].Path, 0, 0, 0)
		if err != nil {
			return nil, huma.Error500InternalServerError("fetch", err)
		}
		rel := content.Path
		if v, verr := indexView(st); verr == nil {
			rel = v.rel(content.Path)
		}
		out := &vectorStoreFetchOut{}
		out.Body.ID = in.Index + ":" + rel
		out.Body.Title = content.Title
		out.Body.Text = content.Text
		out.Body.URL = "/v1/vector_stores/" + url.PathEscape(in.Index) + "/fetch?id=" + url.QueryEscape(rel)
		out.Body.Metadata.Index = in.Index
		out.Body.Metadata.DocID = content.Path
		out.Body.Metadata.Rel = rel
		out.Body.Metadata.Pages = len(content.Pages)
		out.Body.Metadata.Truncated = content.Truncated
		return out, nil
	}
}

// mergeFacetSum folds one index's facet rows into the cross-index sum, keyed
// by (facet key, value): the same kind=guide in two indexes is two documents,
// not one. The order of the keys in the input is preserved by facetSumList.
func mergeFacetSum(sum map[string]int, fs []raglit.Facet) map[string]int {
	for _, f := range fs {
		sum[f.Key+"="+f.Value] += f.Count
	}
	return sum
}

// facetSumList renders the summed facets as the []Facet the endpoint returns,
// sorted by key then value so the output is deterministic.
func facetSumList(sum map[string]int) []raglit.Facet {
	keys := make([]string, 0, len(sum))
	for k := range sum {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]raglit.Facet, 0, len(keys))
	for _, k := range keys {
		i := strings.IndexByte(k, '=')
		out = append(out, raglit.Facet{Key: k[:i], Value: k[i+1:], Count: sum[k]})
	}
	return out
}

type figureRow struct {
	Index       string  `json:"index"`
	MediaID     int64   `json:"media_id"`
	Path        string  `json:"path"`
	Title       string  `json:"title"`
	Page        int     `json:"page"`
	Description string  `json:"description"`
	ImagePath   string  `json:"image_path"`
	FragmentID  int64   `json:"fragment_id"`
	Score       float64 `json:"score"`
}
type searchFiguresIn struct {
	Query    string `query:"q"`
	Index    string `query:"index"`
	Path     string `query:"path"`
	Limit    int    `query:"n"`
	Siblings string `query:"siblings" doc:"a branch also searches its readable sibling branches; \"false\" to search the branch alone"`
}
type searchFiguresOut struct {
	Body struct {
		Figures []figureRow `json:"figures"`
	}
}

func searchFiguresOp(reg *raglit.Registry, defLimit int) func(context.Context, *searchFiguresIn) (*searchFiguresOut, error) {
	return func(ctx context.Context, in *searchFiguresIn) (*searchFiguresOut, error) {
		if in.Query == "" {
			return nil, huma.Error400BadRequest("q is required")
		}
		limit := in.Limit
		if limit <= 0 {
			limit = defLimit
		}
		out := &searchFiguresOut{}
		out.Body.Figures = []figureRow{}
		plan := planSearch(ctx, reg, in.Index, siblingsOn(in.Siblings))
		for _, name := range plan.names {
			st, err := reg.Read(ctx, name)
			if err != nil {
				continue
			}
			search := st.SearchFiguresPath
			if plan.own[name] {
				search = st.SearchFiguresOwnLayer
			}
			figs, err := search(ctx, in.Query, in.Path, limit)
			if err != nil {
				continue // no embedder on this index → skip
			}
			for _, f := range figs {
				title := f.Title
				if title == "" {
					title = f.Path
				}
				out.Body.Figures = append(out.Body.Figures, figureRow{
					Index: name, MediaID: f.MediaID, Path: f.Path, Title: title, Page: f.Page,
					Description: f.Description, ImagePath: f.ImagePath, FragmentID: f.FragmentID, Score: f.Score,
				})
			}
		}
		sort.SliceStable(out.Body.Figures, func(i, j int) bool { return out.Body.Figures[i].Score > out.Body.Figures[j].Score })
		if len(out.Body.Figures) > limit {
			out.Body.Figures = out.Body.Figures[:limit]
		}
		return out, nil
	}
}

type ingestIn struct {
	// Index as a QUERY parameter, matching every sibling endpoint.
	//
	// It was body-only, and that inconsistency is a silent one: a caller who
	// spells it the way /status, /search, /api/documents and /api/reread all
	// take it gets no error, no warning, and their work queued into the DEFAULT
	// index. Which is exactly what happened to this daemon's own UI.
	Index string `query:"index"`
	Body  struct {
		Targets []string `json:"targets"`
		Index   string   `json:"index,omitempty"`
		Title   string   `json:"title,omitempty"`
		// Fresh re-reads each target even if nothing changed, skipping both the
		// unchanged-bytes fast path and the cross-index pool. Additive and
		// optional: an older client omits it and gets the cached behaviour.
		Fresh bool `json:"fresh,omitempty"`
		// Scope is the client's project directory: an index whose scopes
		// were never set takes it (raglit/indexscope.go).
		Scope string `json:"scope,omitempty"`
		// Explain is a pre-flight report: compute every decision the real
		// ingest would make and write nothing.
		Explain bool `json:"explain,omitempty"`
		// Analyze is the post-hoc question: dump what is already STORED for
		// each target (fragments as stored, identity caption/summary, the
		// origin='identity' fragment). Read-only; an error when a target is not
		// in the index.
		Analyze bool `json:"analyze,omitempty"`
	}
}
type ingestOut struct {
	Body struct {
		Queued int     `json:"queued"`
		JobIDs []int64 `json:"job_ids"`
		// Ignored counts targets an ignore pattern refused (index Controls).
		Ignored int    `json:"ignored,omitempty"`
		Index   string `json:"index"`
		// Explain carries the pre-flight reports when the explain flag is set.
		Explain []raglit.ExplainReport `json:"explain,omitempty"`
		// Analyze carries the post-hoc dumps when the analyze flag is set.
		Analyze []raglit.AnalyzeReport `json:"analyze,omitempty"`
	}
}

// ingestFragParams carries the resolved fragment parameters from the daemon's
// config so explain can report what the real ingest would use.
type ingestFragParams struct {
	Window, Stride, Floor, EmbedLimit int
}

func ingestOp(reg *raglit.Registry, fp ingestFragParams) func(context.Context, *ingestIn) (*ingestOut, error) {
	return func(ctx context.Context, in *ingestIn) (*ingestOut, error) {
		if err := requireHostPaths(ctx, reg, in.Body.Targets); err != nil {
			return nil, err
		}
		// The body still wins when both are given, so existing callers are
		// unaffected; the query parameter is the fallback nobody had.
		idx := in.Body.Index
		if idx == "" {
			idx = in.Index
		}
		// Explain: pre-flight report, writes nothing. Branch before writeIdx
		// (which creates the index) so the tree is left exactly as it was found.
		if in.Body.Explain {
			st, err := reg.Existing(idx)
			if err != nil {
				// Index doesn't exist yet — that's fine: explain reports a fresh
				// document into a new index.
				st = nil
			}
			out := &ingestOut{}
			out.Body.Index = defaultIndexName(idx)
			reports := make([]raglit.ExplainReport, 0, len(in.Body.Targets))
			for _, t := range in.Body.Targets {
				rep, err := raglit.Explain(ctx, reg, st, raglit.ExplainInput{URL: t, Index: out.Body.Index, Window: fp.Window, Stride: fp.Stride, Floor: fp.Floor, EmbedLimit: fp.EmbedLimit})
				if err != nil {
					return nil, huma.Error500InternalServerError("explain", err)
				}
				reports = append(reports, *rep)
			}
			out.Body.Explain = reports
			return out, nil
		}
		// Analyze: post-hoc dump of what is already stored. The index must
		// exist — there is nothing to read about a document not in it — so
		// branch after writeIdx (which creates it on demand) and before
		// EnqueueFresh (which queues work). Read-only: it dumps, it writes no
		// job and no fragment.
		if in.Body.Analyze {
			st, err := writeIdx(ctx, reg, idx)
			if err != nil {
				return nil, err
			}
			out := &ingestOut{}
			out.Body.Index = defaultIndexName(idx)
			reports := make([]raglit.AnalyzeReport, 0, len(in.Body.Targets))
			for _, t := range in.Body.Targets {
				rep, err := raglit.Analyze(ctx, st, t)
				if err != nil {
					return nil, huma.Error500InternalServerError("analyze", err)
				}
				reports = append(reports, *rep)
			}
			out.Body.Analyze = reports
			return out, nil
		}
		st, err := writeIdx(ctx, reg, idx)
		if err != nil {
			return nil, err
		}
		if in.Body.Scope != "" {
			if err := applyScope(st, nil, nil, nil, nil, in.Body.Scope); err != nil {
				return nil, huma.Error500InternalServerError("scope", err)
			}
		}
		ids := make([]int64, 0, len(in.Body.Targets))
		ignored := 0
		for _, t := range in.Body.Targets {
			id, err := st.EnqueueFresh(t, in.Body.Title, in.Body.Fresh)
			if errors.Is(err, raglit.ErrIgnored) {
				ignored++
				continue
			}
			if err != nil {
				return nil, huma.Error500InternalServerError("enqueue", err)
			}
			ids = append(ids, id)
		}
		out := &ingestOut{}
		out.Body.Queued = len(ids)
		out.Body.Ignored = ignored
		out.Body.JobIDs = ids
		out.Body.Index = defaultIndexName(idx)
		return out, nil
	}
}

type jobOut struct {
	raglit.JobInfo
	ETASeconds float64           `json:"eta_seconds"`
	Stages     []raglit.JobStage `json:"stages"`
}
type jobsIn struct {
	Index string `query:"index"`
	State string `query:"state"`
	Limit int    `query:"limit"`
	// ID answers for ONE job, ignoring state and limit. A citation is a link to a
	// specific job, and the last-N window it used to land in routinely does not
	// contain it — see Store.Job.
	ID int64 `query:"id"`
}
type jobsOut struct {
	Body struct {
		Jobs []jobOut `json:"jobs"`
	}
}

func listJobs(reg *raglit.Registry) func(context.Context, *jobsIn) (*jobsOut, error) {
	return func(ctx context.Context, in *jobsIn) (*jobsOut, error) {
		st, err := readIdx(ctx, reg, in.Index)
		if err != nil {
			return nil, err
		}
		limit := in.Limit
		if limit <= 0 {
			limit = 100
		}
		var jobs []raglit.JobInfo
		if in.ID > 0 {
			j, err := st.Job(in.ID)
			if err != nil {
				return nil, huma.Error404NotFound(fmt.Sprintf("no job %d in %s", in.ID, defaultIndexName(in.Index)))
			}
			jobs = []raglit.JobInfo{j}
		} else if jobs, err = st.Jobs(in.State, limit); err != nil {
			return nil, huma.Error500InternalServerError("jobs", err)
		}
		snap, _ := st.IndexStatus()
		eta := map[int64]float64{}
		for _, it := range snap.Items {
			eta[it.ID] = it.ETASeconds
		}
		out := &jobsOut{}
		out.Body.Jobs = []jobOut{}
		for _, j := range jobs {
			stages, _ := st.JobStages(j.ID)
			if stages == nil {
				stages = []raglit.JobStage{}
			}
			out.Body.Jobs = append(out.Body.Jobs, jobOut{JobInfo: j, ETASeconds: eta[j.ID], Stages: stages})
		}
		return out, nil
	}
}

// The merged feed: ingest_jobs and identity_jobs as one timeline (Store.Activity).
// Kind and state compose; the store answers the union in one query, newest
// enqueued_at first. The Activity pane (web/src/panes/Activity.tsx) is the
// consumer: it shows BOTH queues, so an index captioning fifty documents does
// not read as idle on the jobs view.
type activityIn struct {
	Index string `query:"index" doc:"index name (default: the default index)"`
	Kind  string `query:"kind" doc:"ingest|caption|tags|extract; empty = both queues"`
	State string `query:"state" doc:"pending|running|done|error|skipped; empty = all"`
	Limit int    `query:"limit" doc:"max rows (default 100)"`
}

type activityOut struct {
	Body struct {
		Items []raglit.ActivityItem `json:"items"`
	}
}

func listActivity(reg *raglit.Registry) func(context.Context, *activityIn) (*activityOut, error) {
	return func(ctx context.Context, in *activityIn) (*activityOut, error) {
		st, err := readIdx(ctx, reg, in.Index)
		if err != nil {
			return nil, err
		}
		items, err := st.Activity(in.Kind, in.State, in.Limit)
		if err != nil {
			return nil, huma.Error500InternalServerError("activity", err)
		}
		out := &activityOut{}
		out.Body.Items = items
		if out.Body.Items == nil {
			out.Body.Items = []raglit.ActivityItem{}
		}
		return out, nil
	}
}

type jobActionIn struct {
	Index string `query:"index"`
	Body  struct {
		ID int64 `json:"id"`
	}
}
type okOut struct {
	Body struct {
		OK bool  `json:"ok"`
		ID int64 `json:"id"`
	}
}

func jobAction(reg *raglit.Registry, action func(*raglit.Store, int64) error) func(context.Context, *jobActionIn) (*okOut, error) {
	return func(ctx context.Context, in *jobActionIn) (*okOut, error) {
		st, err := writeIdx(ctx, reg, in.Index)
		if err != nil {
			return nil, err
		}
		if err := action(st, in.Body.ID); err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		out := &okOut{}
		out.Body.OK = true
		out.Body.ID = in.Body.ID
		return out, nil
	}
}

// Bulk job controls act on a whole state, not one id: retry every failed
// job, or delete every done row. The input carries only the index, so the
// request body is an empty object; the answer reports how many rows moved.
type bulkJobIn struct {
	Index string `query:"index"`
	Body  struct{}
}
type bulkJobOut struct {
	Body struct {
		OK    bool `json:"ok"`
		Count int  `json:"count"`
	}
}

func bulkJobAction(reg *raglit.Registry, action func(*raglit.Store) (int, error)) func(context.Context, *bulkJobIn) (*bulkJobOut, error) {
	return func(ctx context.Context, in *bulkJobIn) (*bulkJobOut, error) {
		st, err := writeIdx(ctx, reg, in.Index)
		if err != nil {
			return nil, err
		}
		n, err := action(st)
		if err != nil {
			return nil, huma.Error500InternalServerError("bulk job action", err)
		}
		out := &bulkJobOut{}
		out.Body.OK = true
		out.Body.Count = n
		return out, nil
	}
}

type documentsIn struct {
	Index string `query:"index"`
}
type documentsOut struct {
	Body struct {
		// Root is the directory display paths are relative to (docroot.go).
		Root      string   `json:"root,omitempty"`
		Documents []docRow `json:"documents"`
	}
}

// docRow is a document as listed: its summary plus its display path. Path stays
// the indexed path so existing callers keep joining on it; Rel is what a person
// is shown and what every document endpoint accepts back.
//
// Name and Kind repeat GenName and GenKind under the names a search hit uses, so
// the list and the hits spell "what this document is" the same way.
type docRow struct {
	raglit.DocSummary
	Rel  string `json:"rel"`
	Name string `json:"name,omitempty"`
	Kind string `json:"kind,omitempty"`
}

func documentsOp(reg *raglit.Registry) func(context.Context, *documentsIn) (*documentsOut, error) {
	return func(ctx context.Context, in *documentsIn) (*documentsOut, error) {
		st, err := readIdx(ctx, reg, in.Index)
		if err != nil {
			return nil, err
		}
		docs, err := st.Documents()
		if err != nil {
			return nil, huma.Error500InternalServerError("documents", err)
		}
		v, err := indexView(st)
		if err != nil {
			return nil, huma.Error500InternalServerError("documents", err)
		}
		out := &documentsOut{}
		out.Body.Root = v.Root
		out.Body.Documents = make([]docRow, 0, len(docs))
		for _, d := range docs {
			out.Body.Documents = append(out.Body.Documents, docRow{DocSummary: d, Rel: v.rel(d.Path), Name: d.GenName, Kind: d.GenKind})
		}
		return out, nil
	}
}

type docReviewIn struct {
	Index string `query:"index"`
	Path  string `query:"path"`
}
type docReviewOut struct {
	Body struct {
		Path  string              `json:"path"`
		Title string              `json:"title"`
		Pages []raglit.PageReview `json:"pages"`
	}
}

func docReviewOp(reg *raglit.Registry) func(context.Context, *docReviewIn) (*docReviewOut, error) {
	return func(ctx context.Context, in *docReviewIn) (*docReviewOut, error) {
		if in.Path == "" {
			return nil, huma.Error400BadRequest("path is required")
		}
		st, err := readIdx(ctx, reg, in.Index)
		if err != nil {
			return nil, err
		}
		title, pages, err := st.DocReview(in.Path)
		if err != nil {
			return nil, huma.Error500InternalServerError("doc", err)
		}
		if pages == nil {
			pages = []raglit.PageReview{}
		}
		out := &docReviewOut{}
		out.Body.Path, out.Body.Title, out.Body.Pages = in.Path, title, pages
		return out, nil
	}
}

type reocrIn struct {
	Index string `query:"index"`
	Body  struct {
		Path string `json:"path"`
		Page int    `json:"page"`
	}
}
type reocrOut struct {
	Body struct {
		Page   int    `json:"page"`
		Engine string `json:"engine"`
		Text   string `json:"text"`
	}
}

func reocrOp(reg *raglit.Registry, lf *llmFlags, home raglit.Home) func(context.Context, *reocrIn) (*reocrOut, error) {
	return func(ctx context.Context, in *reocrIn) (*reocrOut, error) {
		st, err := writeIdx(ctx, reg, in.Index)
		if err != nil {
			return nil, err
		}
		img, err := st.PageImagePath(in.Body.Path, in.Body.Page)
		if err != nil || img == "" || !isUnder(img, st.PagesRoot()) {
			return nil, huma.Error404NotFound("no saved page image for that page")
		}
		data, err := os.ReadFile(img)
		if err != nil {
			return nil, huma.Error500InternalServerError("read image", err)
		}
		text, engine, err := buildToolOCR(lf, home).PageWithEngine(ctx, raglit.PageImage{
			Page: in.Body.Page, Mime: mimeForImage(img), Data: data,
		})
		if err != nil {
			return nil, huma.Error500InternalServerError("reocr", err)
		}
		out := &reocrOut{}
		out.Body.Page, out.Body.Engine, out.Body.Text = in.Body.Page, engine, text
		return out, nil
	}
}

type findDocRow struct {
	Index     string `json:"index"`
	Path      string `json:"path"`
	Title     string `json:"title"`
	Fragments int    `json:"fragments"`
	Pages     int    `json:"pages"`
	Vision    int    `json:"vision"`
	FragMode  string `json:"frag_mode"`
	// ContentHash is the sha256 of the source bytes, so a client that pushes
	// documents can tell which changed.
	ContentHash string `json:"content_hash,omitempty"`
}
type findDocumentsIn struct {
	Name  string `query:"name"`
	Index string `query:"index"`
}
type findDocumentsOut struct {
	Body struct {
		Documents []findDocRow `json:"documents"`
	}
}

func findDocumentsOp(reg *raglit.Registry) func(context.Context, *findDocumentsIn) (*findDocumentsOut, error) {
	return func(ctx context.Context, in *findDocumentsIn) (*findDocumentsOut, error) {
		out := &findDocumentsOut{}
		out.Body.Documents = []findDocRow{}
		name := strings.ToLower(strings.TrimSpace(in.Name))
		for _, idx := range selectIndexes(ctx, reg, in.Index) {
			st, err := reg.Read(ctx, idx)
			if err != nil {
				continue
			}
			docs, err := st.Documents()
			if err != nil {
				return nil, huma.Error500InternalServerError("find", err)
			}
			for _, d := range docs {
				if name != "" && !strings.Contains(strings.ToLower(d.Path), name) && !strings.Contains(strings.ToLower(d.Title), name) {
					continue
				}
				out.Body.Documents = append(out.Body.Documents, findDocRow{
					Index: idx, Path: d.Path, Title: d.Title,
					Fragments: d.Fragments, Pages: d.Pages, Vision: d.Vision, FragMode: d.FragMode,
					ContentHash: d.ContentHash,
				})
			}
		}
		return out, nil
	}
}

type getDocumentIn struct {
	Path     string `query:"path"`
	Page     int    `query:"page"`
	From     int    `query:"from"`
	To       int    `query:"to"`
	MaxChars int    `query:"max_chars"`
	Offset   int    `query:"offset"`
	Query    string `query:"query"`
	Index    string `query:"index"`
	// Session joins this fetch to the search that produced its hit, in the
	// quality log (F41): same session id as the search's ?session=.
	Session string `query:"session"`
}
type getDocumentOut struct {
	Body struct {
		Index string `json:"index"`
		raglit.DocContent
	}
}

func getDocumentOp(reg *raglit.Registry, watch *watcher) func(context.Context, *getDocumentIn) (*getDocumentOut, error) {
	return func(ctx context.Context, in *getDocumentIn) (*getDocumentOut, error) {
		if in.Path == "" {
			return nil, huma.Error400BadRequest("path is required")
		}
		type cand struct{ index, path string }
		var cands []cand
		for _, idx := range selectIndexes(ctx, reg, in.Index) {
			st, err := reg.Read(ctx, idx)
			if err != nil {
				continue
			}
			ms, err := st.MatchDocuments(in.Path)
			if err != nil {
				return nil, huma.Error500InternalServerError("resolve", err)
			}
			for _, m := range ms {
				cands = append(cands, cand{idx, m.Path})
			}
		}
		if len(cands) == 0 {
			return nil, huma.Error404NotFound(fmt.Sprintf("no document matches %q", in.Path))
		}
		if len(cands) > 1 {
			return nil, huma.Error409Conflict(fmt.Sprintf("%q is ambiguous — matches %d documents; pass a more specific path or set index", in.Path, len(cands)))
		}
		from, to := in.From, in.To
		if in.Page > 0 {
			from, to = in.Page, in.Page
		}
		st, err := readIdx(ctx, reg, cands[0].index)
		if err != nil {
			return nil, err
		}
		content, err := st.DocTextOpts(cands[0].path, from, to, in.MaxChars, raglit.DocContentOpts{
			Offset: in.Offset,
			Query:  in.Query,
		})
		if err != nil {
			return nil, huma.Error500InternalServerError("get_document", err)
		}
		out := &getDocumentOut{}
		out.Body.Index, out.Body.DocContent = cands[0].index, content
		// Quality log (F41): what was fetched and how much came back, so a hit's
		// fate (fetched, cited, never touched) can be joined back later.
		recordGetDocument(watch, ctx, "", content.Path, content.Path, cands[0].index, in.Session, len(content.Text))
		return out, nil
	}
}

// citeIn is the body of POST /api/cite: the agent says the answer it is
// writing referenced this document. doc_id is the document's path (what a
// search hit's doc_id carries), index the index it came from, session the
// session that ran the search.
type citeIn struct {
	Body struct {
		DocID   string `json:"doc_id"`
		Index   string `json:"index,omitempty"`
		Session string `json:"session,omitempty"`
	}
}
type citeOut struct {
	Body struct {
		Recorded bool `json:"recorded"`
	}
}

// citeOp records a citation in the quality log. It does not touch the index:
// the document is already there, this is the log line that lets
// JoinFetchesToSearch mark the hit "cited" rather than "fetched".
func citeOp(watch *watcher) func(context.Context, *citeIn) (*citeOut, error) {
	return func(ctx context.Context, in *citeIn) (*citeOut, error) {
		if in.Body.DocID == "" {
			return nil, huma.Error400BadRequest("doc_id is required")
		}
		recordCite(watch, ctx, "", in.Body.DocID, in.Body.Index, in.Body.Session)
		out := &citeOut{}
		out.Body.Recorded = true
		return out, nil
	}
}

type poolStatsOut struct {
	Body raglit.PoolStats
}

func poolStatsOp(reg *raglit.Registry, pool *raglit.Pool) func(context.Context, *struct{}) (*poolStatsOut, error) {
	return func(ctx context.Context, _ *struct{}) (*poolStatsOut, error) {
		if err := requireAdmin(ctx, reg); err != nil {
			return nil, err
		}
		st, err := pool.Stats()
		if err != nil {
			return nil, huma.Error500InternalServerError("pool", err)
		}
		return &poolStatsOut{Body: st}, nil
	}
}

type poolGCIn struct {
	Body struct {
		MaxBytes    int64   `json:"max_bytes,omitempty"`
		MaxEntries  int     `json:"max_entries,omitempty"`
		MaxAgeHours float64 `json:"max_age_hours,omitempty"`
	}
}
type poolGCOut struct {
	Body struct {
		Evicted int `json:"evicted"`
	}
}

// poolGCOp runs pool eviction, defaulting to the daemon's configured budget when
// the request omits a limit.
func poolGCOp(reg *raglit.Registry, pool *raglit.Pool, def raglit.GCPolicy) func(context.Context, *poolGCIn) (*poolGCOut, error) {
	return func(ctx context.Context, in *poolGCIn) (*poolGCOut, error) {
		if err := requireAdmin(ctx, reg); err != nil {
			return nil, err
		}
		pol := def
		if in.Body.MaxBytes > 0 {
			pol.MaxBytes = in.Body.MaxBytes
		}
		if in.Body.MaxEntries > 0 {
			pol.MaxEntries = in.Body.MaxEntries
		}
		if in.Body.MaxAgeHours > 0 {
			pol.MaxAgeUnused = time.Duration(in.Body.MaxAgeHours * float64(time.Hour))
		}
		n, err := pool.GC(pol)
		if err != nil {
			return nil, huma.Error500InternalServerError("pool gc", err)
		}
		out := &poolGCOut{}
		out.Body.Evicted = n
		return out, nil
	}
}

type listBranchesOut struct {
	Body struct {
		Branches []raglit.BranchInfo `json:"branches"`
	}
}

func listBranchesOp(reg *raglit.Registry) func(context.Context, *struct{}) (*listBranchesOut, error) {
	return func(ctx context.Context, _ *struct{}) (*listBranchesOut, error) {
		all, err := reg.ListBranches()
		if err != nil {
			return nil, huma.Error500InternalServerError("branches", err)
		}
		bs := []raglit.BranchInfo{}
		for _, b := range all {
			if reg.CanRead(ctx, b.Name) {
				bs = append(bs, b)
			}
		}
		out := &listBranchesOut{}
		out.Body.Branches = bs
		return out, nil
	}
}

type forkBranchIn struct {
	Body struct {
		Name   string `json:"name"`
		Parent string `json:"parent,omitempty"`
	}
}
type forkBranchOut struct {
	Body struct {
		OK     bool   `json:"ok"`
		Name   string `json:"name"`
		Parent string `json:"parent"`
	}
}

func forkBranchOp(reg *raglit.Registry) func(context.Context, *forkBranchIn) (*forkBranchOut, error) {
	return func(ctx context.Context, in *forkBranchIn) (*forkBranchOut, error) {
		parent := in.Body.Parent
		if parent == "" {
			parent = "default"
		}
		if err := reg.ForkBranchAs(ctx, in.Body.Name, parent); err != nil {
			if errors.Is(err, raglit.ErrNoIndex) {
				return nil, huma.Error404NotFound(err.Error())
			}
			return nil, huma.Error400BadRequest(err.Error())
		}
		out := &forkBranchOut{}
		out.Body.OK, out.Body.Name, out.Body.Parent = true, in.Body.Name, parent
		return out, nil
	}
}

type deleteBranchIn struct {
	Name string `query:"name"`
}

type branchDiffOut struct {
	Body struct {
		Name    string                `json:"name"`
		Parent  string                `json:"parent"`
		Changes []raglit.BranchChange `json:"changes"`
	}
}

func branchDiffOp(reg *raglit.Registry) func(context.Context, *deleteBranchIn) (*branchDiffOut, error) {
	return func(ctx context.Context, in *deleteBranchIn) (*branchDiffOut, error) {
		parent := reg.ParentOf(in.Name)
		if parent == "" {
			if !reg.CanRead(ctx, in.Name) {
				return nil, idxErr(raglit.ErrNoIndex)
			}
			return nil, huma.Error400BadRequest(fmt.Sprintf("%q is not a branch", in.Name))
		}
		st, err := reg.Read(ctx, in.Name)
		if err != nil {
			return nil, idxErr(err)
		}
		ch, err := st.BranchDiff()
		if err != nil {
			return nil, huma.Error500InternalServerError("branch diff", err)
		}
		out := &branchDiffOut{}
		out.Body.Name, out.Body.Parent = in.Name, parent
		out.Body.Changes = ch
		if ch == nil {
			out.Body.Changes = []raglit.BranchChange{}
		}
		return out, nil
	}
}

type deleteIndexIn struct {
	Name      string `query:"name" required:"true" doc:"index to delete"`
	PurgePool bool   `query:"purge_pool" doc:"also remove this index's documents from the shared pool, where no other index holds them"`
}

// deleteIndexOp drops an index's storage. The POOL survives: it holds the
// expensive half (extract/OCR/segment/embed, keyed by recipe+file and shared by
// every index) and this index is rebuildable from it with no model calls. What
// governs pool lifetime is Pool.GC, not this.
func deleteIndexOp(reg *raglit.Registry, pool *raglit.Pool, watch *watcher) func(context.Context, *deleteIndexIn) (*okOut, error) {
	return func(ctx context.Context, in *deleteIndexIn) (*okOut, error) {
		name := raglit.NormalizeIndexName(in.Name)
		var hashes []string
		if in.PurgePool && pool != nil && reg.CanRead(ctx, name) {
			var err error
			if hashes, err = reg.ExclusiveHashes([]string{name}); err != nil {
				return nil, huma.Error500InternalServerError("purge", err)
			}
		}
		if err := reg.DeleteAs(ctx, in.Name, false); err != nil {
			if e := idxErr(err); errors.Is(err, raglit.ErrNoIndex) || errors.Is(err, raglit.ErrForbidden) {
				return nil, e
			}
			return nil, huma.Error400BadRequest(err.Error())
		}
		if watch != nil {
			if err := watch.RemoveIndex(name); err != nil {
				return nil, huma.Error500InternalServerError("unwatch", err)
			}
		}
		if len(hashes) > 0 {
			if _, err := pool.PurgeFiles(hashes); err != nil {
				return nil, huma.Error500InternalServerError("purge", err)
			}
		}
		out := &okOut{}
		out.Body.OK = true
		return out, nil
	}
}

func deleteBranchOp(reg *raglit.Registry) func(context.Context, *deleteBranchIn) (*okOut, error) {
	return func(ctx context.Context, in *deleteBranchIn) (*okOut, error) {
		if err := reg.DeleteAs(ctx, in.Name, true); err != nil {
			if e := idxErr(err); errors.Is(err, raglit.ErrNoIndex) || errors.Is(err, raglit.ErrForbidden) {
				return nil, e
			}
			return nil, huma.Error400BadRequest(err.Error())
		}
		out := &okOut{}
		out.Body.OK = true
		return out, nil
	}
}

type listWatchesOut struct {
	Body struct {
		Watches []watchInfo `json:"watches"`
	}
}

func listWatchesOp(reg *raglit.Registry, w *watcher) func(context.Context, *struct{}) (*listWatchesOut, error) {
	return func(ctx context.Context, _ *struct{}) (*listWatchesOut, error) {
		if err := requireAdmin(ctx, reg); err != nil {
			return nil, err
		}
		out := &listWatchesOut{}
		out.Body.Watches = w.List()
		if out.Body.Watches == nil {
			out.Body.Watches = []watchInfo{}
		}
		return out, nil
	}
}

type addWatchIn struct {
	Body struct {
		Home string `json:"home"`
	}
}

func addWatchOp(reg *raglit.Registry, w *watcher) func(context.Context, *addWatchIn) (*okOut, error) {
	return func(ctx context.Context, in *addWatchIn) (*okOut, error) {
		if err := requireAdmin(ctx, reg); err != nil {
			return nil, err
		}
		if in.Body.Home == "" {
			return nil, huma.Error400BadRequest("home is required")
		}
		if err := w.Add(in.Body.Home); err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		out := &okOut{}
		out.Body.OK = true
		return out, nil
	}
}

type removeWatchIn struct {
	Home string `query:"home"`
}

func removeWatchOp(reg *raglit.Registry, w *watcher) func(context.Context, *removeWatchIn) (*okOut, error) {
	return func(ctx context.Context, in *removeWatchIn) (*okOut, error) {
		if err := requireAdmin(ctx, reg); err != nil {
			return nil, err
		}
		if err := w.Remove(in.Home); err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		out := &okOut{}
		out.Body.OK = true
		return out, nil
	}
}

type ocrToolIn struct {
	Body struct {
		Path string `json:"path,omitempty"`
		Data string `json:"data,omitempty"`
		Mime string `json:"mime,omitempty"`
	}
}
type ocrToolOut struct {
	Body ocrOut
}

// ocrToolOp is the daemon side of the MCP `ocr` tool: resolve a path/base64 doc
// to a temp file, run the format router + OCR cascade, return paged text.
func ocrToolOp(reg *raglit.Registry, lf *llmFlags, home raglit.Home) func(context.Context, *ocrToolIn) (*ocrToolOut, error) {
	return func(ctx context.Context, in *ocrToolIn) (*ocrToolOut, error) {
		// Inline data is the caller's own bytes; a path is a file on this host.
		if in.Body.Path != "" {
			if err := requireAdmin(ctx, reg); err != nil {
				return nil, err
			}
		}
		fp, cleanup, err := resolveDoc(in.Body.Path, in.Body.Data, in.Body.Mime)
		if err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		defer cleanup()
		res, err := ocrDocument(ctx, buildToolOCR(lf, home), fp)
		if err != nil {
			return nil, huma.Error500InternalServerError("ocr", err)
		}
		return &ocrToolOut{Body: res}, nil
	}
}

// defaultIndexName echoes the requested index for an output, defaulting empty to
// "default" (matching reg.Get's normalization for the common case).
func defaultIndexName(name string) string {
	if strings.TrimSpace(name) == "" {
		return "default"
	}
	return name
}

// pageLayoutOut is one page seen three ways: the boxes the model reported, the
// raw transcription it produced, and the text the index actually holds.
type pageLayoutOut struct {
	Body *raglit.PageLayout
}

func pageLayoutOp(reg *raglit.Registry) func(context.Context, *struct {
	Index string `query:"index"`
	Path  string `query:"path"`
	Page  int    `query:"page"`
}) (*pageLayoutOut, error) {
	return func(ctx context.Context, in *struct {
		Index string `query:"index"`
		Path  string `query:"path"`
		Page  int    `query:"page"`
	}) (*pageLayoutOut, error) {
		st, err := readIdx(ctx, reg, in.Index)
		if err != nil {
			return nil, err
		}
		page := in.Page
		if page < 1 {
			page = 1
		}
		pl, err := st.PageLayoutFor(in.Path, page)
		if err != nil {
			return nil, huma.Error404NotFound(err.Error())
		}
		return &pageLayoutOut{Body: pl}, nil
	}
}

type channelsOut struct {
	Body struct {
		Channels []raglit.ChannelStat `json:"channels"`
	}
}

// modelChannelsOp reports the per-model admission channels.
//
// These widths are LEARNED — a model starts at one slot and widens only while
// calls succeed, halving whenever the server pushes back — and a learned number
// nobody can see is indistinguishable from a bug. When ingest is slower than
// expected this is the first thing to read: a model sitting at width 1 with a
// high 429 count is being throttled, not broken.
func modelChannelsOp(lf *llmFlags) func(context.Context, *struct{}) (*channelsOut, error) {
	return func(_ context.Context, _ *struct{}) (*channelsOut, error) {
		out := &channelsOut{}
		out.Body.Channels = []raglit.ChannelStat{}
		if lf != nil && lf.chans != nil {
			out.Body.Channels = lf.chans.Stats()
		}
		return out, nil
	}
}

type emailIn struct {
	Index string `query:"index"`
	Path  string `query:"path"`
}
type emailOut struct {
	Body struct {
		Path     string                `json:"path"`
		Messages []raglit.EmailMessage `json:"messages"`
	}
}

// emailThreadOp reads a mail archive into its thread structure.
//
// From the FILE, not from the indexed page text. The index holds a rendering —
// one message per page, four headers kept and the rest counted — which is the
// right transcription and unreadable as a conversation. Parsing that rendering
// back into fields would be a second parser free to disagree with the one that
// wrote it. The archive is on disk and is the source of both.
//
// A path that is not a mail archive is refused rather than answered with an
// empty thread: "this is not an email" and "this email has no messages" are
// different facts and a caller must be able to tell them apart.
func emailThreadOp(reg *raglit.Registry) func(context.Context, *emailIn) (*emailOut, error) {
	return func(ctx context.Context, in *emailIn) (*emailOut, error) {
		if in.Path == "" {
			return nil, huma.Error400BadRequest("path is required")
		}
		st, err := readIdx(ctx, reg, in.Index)
		if err != nil {
			return nil, err
		}
		// The path is read from this host's disk, so it must be a document OF
		// the index — not any archive the daemon's user can open.
		if reg.ACLEnabled() && !indexHolds(st, in.Path) {
			return nil, huma.Error404NotFound("no such document in this index")
		}
		path := strings.TrimPrefix(in.Path, "file://")
		if !raglit.IsMailArchive(path) {
			return nil, huma.Error400BadRequest(filepath.Base(path) + " is not a mail archive (.eml/.mbox)")
		}
		if _, err := os.Stat(path); err != nil {
			return nil, huma.Error404NotFound("the archive is not on disk: " + err.Error())
		}
		// Both locations: current extractions live in raglit's storage, and an
		// archive whose attachments predate the move still has them beside it
		// until the migration runs.
		msgs, err := raglit.EmailMessages(path, raglit.ResolveExtractedAttachments(
			st.AttachmentDirFor(path), st.LegacyAttachmentDirFor(path)))
		if err != nil {
			return nil, huma.Error500InternalServerError("read archive", err)
		}
		out := &emailOut{}
		out.Body.Path = path
		out.Body.Messages = msgs
		if out.Body.Messages == nil {
			out.Body.Messages = []raglit.EmailMessage{}
		}
		return out, nil
	}
}

// reapSessionBranches deletes session branches idle past the TTL, hourly. A
// session's Close deletes nothing (USER 2026-10-30), and a crashed session
// never closes, so this is the only cleanup.
func reapSessionBranches(ctx context.Context, reg *raglit.Registry, home raglit.Home) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		cfg, _, _ := raglit.LoadConfig(home)
		ttl := time.Duration(cfg.SessionBranchTTLHours) * time.Hour
		if names, err := reg.ReapSessionBranches(ttl, time.Now()); err != nil {
			fmt.Fprintf(os.Stderr, "raglit: session branch reaper: %v\n", err)
		} else if len(names) > 0 {
			fmt.Fprintf(os.Stderr, "raglit: removed %d session branch(es) idle past the TTL: %s\n", len(names), strings.Join(names, ", "))
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
