// Package raglit is a local, composable document RAG index.
//
// The whole index is ONE portable SQLite file. SQLite's FTS5 extension gives
// BM25 lexical ranking built in, so "BM25" and "the document:page:fragment
// index" collapse into a single dependency — modernc.org/sqlite, which is
// pure-Go (no CGo) and thus builds to a single static binary. That is the point
// of raglit: a tool small enough to drop into any workflow (index a folder,
// grep it semantically) that scales up to a real service by swapping the
// agent.DocFinder impl (see finder.go) for a remote one — no rewrite.
//
// Grain: documents → fragments(page, ord, text). A "fragment" is one indexable
// unit (a paragraph, a chunk, an OCR'd page region); page + ord locate it back
// in the source so a hit is a precise citation, not just "somewhere in the PDF".
//
// Vectors are deliberately absent in v1. FTS5 lexical BM25 is the floor; a
// vector sidecar (sqlite-vec, or a custom NSW file) is added only if lexical
// recall proves insufficient — measured, not assumed.
//
// # Embedder surface
//
// A program may embed this package as a library (dund does). The surface it
// may rely on is:
//   - OpenHome and OpenIndex (with Home); StoreSet;
//     Models (OnUsage, Code), NewWorker, NewChannels, NewEmbedder (with VectorClient),
//     NewIdentifier, Models.Identifier, NewSegmenter (Segmenter.SegmentText,
//     SegResult.Degraded).
//   - Code index: CodeSegmenter and CodeSpan (Models.Code, nil by default);
//     Fragment.StartLine, EndLine and Symbol; Hit.StartLine, EndLine, Symbol
//     and ContentID; Store.FragmentExists(contentID).
//   - Store ingest: Enqueue, Ingest (Document, Fragment), SetEmbedder,
//     SetIdentifier, SetTags (caller-owned tags, also on a path not yet
//     ingested).
//   - Store search: Search, VecSearch, HybridSearch and their Path and
//     Filtered variants with SearchFilter.
//   - Store vectors: EmbedModel, SyncEmbedModel(model, dim), MissingVectors,
//     BackfillVectors, DropVectors; index metadata: Meta, SetMeta.
//   - Store documents: Documents (DocSummary, with ContentHash and AddedAt),
//     DocumentHash, HasAllZeroLineSpans, RemoveDocument,
//     Prune(dry, deleteOriginals) to collect originals, Close.
//   - Branch: SetParent, BranchDiff. Jobs: Jobs, Job, ClaimNext; Hit, Job and
//     JobInfo; Runner (Start, Drain, CutOff, Done).
//   - Worktree branch: OpenBranch, BranchMeta (Root, ParentRoot), WorktreeOf,
//     GCBranches, ErrParentOnly.
//
// api_test.go uses exactly this surface, so a break fails this repository's
// own tests. It follows semantic versioning from v0.5.0; v0.6.0 added the
// vector, metadata, segmentation, listing and tag calls; v0.7.0 added the
// code-index calls above and Models.OnUsage; v0.8.0 adds the worktree branch
// calls. Everything else in
// the package is internal to raglit and may change in any release.
package raglit

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	_ "embed"

	gen "github.com/iodesystems/raglit/internal/db"

	_ "modernc.org/sqlite"
)

// Store is a handle to one raglit index file. When opened via OpenHome it also
// knows a Home layout and copies ingested originals into it.
type Store struct {
	db       *sql.DB
	q        *gen.Queries // sqlc/metaquery typed CRUD over db (FTS/vec stay raw)
	path     string
	home     Home
	withHome bool
	// indexName is this store's name within its home ("default", or the named
	// index). Set by OpenIndex; empty for a bare Open (":memory:" / raw path),
	// which has no home and no per-index config. Config lookups by index
	// (EmbedModelFor, StrategyFor) key on this.
	indexName string
	// embedder, when set, embeds fragments on ingest and queries for vector and
	// hybrid search; nil → lexical only. Atomic for the same reason as
	// identifier: a reembed swaps it while an ingest or a search on another
	// goroutine reads it. Read it once per operation (textEmbedder), so a swap
	// mid-call cannot pair a nil check with another embedder's use.
	embedder atomic.Pointer[Embedder]
	// vecMu orders vector writes against vector drops. A write of vectors from
	// the text embedder holds it shared, and checks under it that the embedder
	// is still the one that made them (vectorsCurrent); SyncEmbedModel and
	// DropVectors hold it exclusive. An ingest that embedded with the embedder
	// a reembed has just replaced therefore either writes before the drop, and
	// is dropped with the rest, or finds the swap and writes no vectors.
	vecMu sync.RWMutex
	// vecGen counts vector drops (DropVectors, and SyncEmbedModel when it
	// drops), incremented under vecMu held exclusive. A write of vectors made
	// or looked up before a drop (stampEmbed) finds it changed and writes none:
	// with the same embedder, a copy of a dropped vector would otherwise
	// survive the forced re-embed that dropped it (R12a, reuse.go).
	vecGen atomic.Uint64
	// imageEmbedder, when set, embeds figure IMAGES (a CLIP-style tower) for
	// figure search; nil → figures fall back to embedding their DESCRIPTION with
	// the text embedder (same space as fragments, so text queries can match).
	imageEmbedder ImageEmbedder
	// identifier, when set, asks a model what each ingested document IS — a
	// caption, a summary and a kind (identity.go). nil → documents keep only the
	// filename they arrived with.
	// Atomic because NewWorker sets it on an ingest runner while the identity
	// queue reads it on another goroutine.
	identifier atomic.Pointer[Identifier]
	// extractEmailAttachments writes a mail archive's attachments into
	// <archive>.raglit-attachments/ beside it. Off for the same reason, and with
	// more force — one archive can carry 69 files.
	extractEmailAttachments bool
	// parent, when set, makes this Store a BRANCH: reads overlay branch-over-
	// parent at document grain (a branch doc / tombstone shadows the parent's).
	// Writes go to the branch only (copy-on-write). See branch.go.
	parent *Store
	// root and parentRoot, when set (OpenBranch), make this branch translate
	// document paths between its root and its parent's (worktree.go).
	root, parentRoot string
	// ownedParent is the parent handle OpenBranch opened; Close closes it.
	ownedParent *Store
	// authority answers which reading of a source a person ruled governs.
	// See SetAuthorityResolver.
	authority func(source string) (string, bool)
	// missing caches MissingCount (prune.go): counting stats every document,
	// and status is polled.
	missing missingCache
	// act is the in-process counters LiveStatus reads (livestatus.go).
	act activity
}

// SetAuthorityResolver supplies the person's ruling about which reading of a
// source governs (readings.go).
//
// INJECTED, because the rulings live in the trail beside the documents and this
// package must not go looking for it: an index does not know where its corpus
// is, and one that guessed would answer differently depending on where it was
// opened from. Unset → the level order decides, which is the right default for
// a corpus nobody has ruled on.
func (s *Store) SetAuthorityResolver(fn func(source string) (string, bool)) { s.authority = fn }

// SetParent makes this store a branch over p (branch-over-parent overlay reads).
func (s *Store) SetParent(p *Store) { s.parent = p }

// gq returns a generated Queries bound to a transaction (for atomic writes).
func gq(tx gen.DBTX) *gen.Queries { return gen.New(tx) }

// Path is the index file path (or ":memory:").
func (s *Store) Path() string { return s.path }

// DocumentHash returns a document's stored source-content hash, or "" if the doc
// is unknown or has none. The hash is the sha256 hex of the raw source bytes,
// not of the extracted text. The worker uses it to skip re-ingesting unchanged
// content (dedup work).
//
// A branch with a root (OpenBranch) reads through to its parent for a path it
// has no row for and did not tombstone, so a worktree file whose bytes equal the
// main checkout's is skipped rather than copied. A branch with no root does not.
func (s *Store) DocumentHash(path string) (string, error) {
	h, err := s.q.GetDocumentHash(context.Background(), path)
	if errors.Is(err, sql.ErrNoRows) {
		if s.worktree() {
			tomb, terr := s.tombstoned(path)
			if terr != nil {
				return "", terr
			}
			if pp, ok := s.toParent(path); ok && !tomb {
				return s.parent.DocumentHash(pp)
			}
		}
		return "", nil
	}
	return h, err
}

// SetDocumentHash records a document's source-content hash after a successful
// ingest, so an unchanged re-ingest can be skipped. It is the common funnel
// for a re-ingest's hash (the worker calls it on every path that ingests), so
// it also reconciles person-made page readings retained at removal against
// the new hash: matching readings are reapplied, changed ones invalidated.
func (s *Store) SetDocumentHash(path, hash string) error {
	ctx := context.Background()
	return s.writeTx(ctx, func(tx *sql.Conn) error {
		if err := gq(tx).SetDocumentHash(ctx, gen.SetDocumentHashParams{ContentHash: hash, Path: path}); err != nil {
			return err
		}
		return reconcileRetainedReadingsTx(ctx, tx, path, hash)
	})
}

// HasAllZeroLineSpans reports whether a document's own fragments (identity and
// fields excluded) all carry 0/0 line spans, the signature of a pre-R8 text
// ingest. It returns false for a document with no fragments or one that has
// any fragment with a real line span. The one-time backfill uses this to
// decide whether the unchanged-bytes fast path should skip or fall through to
// re-ingest.
func (s *Store) HasAllZeroLineSpans(path string) (bool, error) {
	doc, err := s.q.GetDocumentByPath(context.Background(), path)
	if err != nil {
		return false, err
	}
	var zero, total int
	err = s.db.QueryRow(
		`SELECT SUM(f.start_line = 0 AND f.end_line = 0), COUNT(*)
		   FROM fragments f WHERE f.doc_id = ? AND `+SQLOwnWordsF, doc.ID).
		Scan(&zero, &total)
	if err != nil {
		return false, err
	}
	return total > 0 && zero == total, nil
}

// FindPathByHash returns the path of a DIFFERENT document row that stores the
// same content hash, or ("", nil) when there is no such row.
//
// It is the lookup reconciliation uses when a job's source path no longer
// resolves: the bytes may simply have MOVED, and a document already indexed
// under the new path carries the hash that identifies them. Excluding the
// caller's own path is what keeps a plain re-ingest (same path, same content)
// from finding itself and "moving" onto itself.
func (s *Store) FindPathByHash(hash, path string) (string, error) {
	return s.q.FindPathByHash(context.Background(), gen.FindPathByHashParams{ContentHash: hash, Path: path})
}

// SetJobURL re-points a job at a new URL. Reconciliation uses it when a job's
// stored source path no longer resolves but the same content is indexed at
// another path: the job's identity (its id) is unchanged, only the pointer it
// follows moves, so a subsequent retry ingests the document under the job's
// existing identity.
func (s *Store) SetJobURL(id int64, url string) error {
	return s.q.SetJobURL(context.Background(), gen.SetJobURLParams{Url: url, ID: id})
}

// SetEmbedder enables vector search: fragments are embedded on Ingest and
// VecSearch/HybridSearch become available. nil disables it.
//
// A reembed of an index with ingests in flight is, in this order: SetEmbedder
// with the new embedder, then SyncEmbedModel (or DropVectors), then
// BackfillVectors until it returns 0. An in-flight ingest that embedded with
// the old embedder then leaves no vectors behind (vecMu); its fragments are
// missing a vector, and the backfill embeds them with the new one. The other
// order (drop, then swap) leaves a window in which old vectors survive.
func (s *Store) SetEmbedder(e *Embedder) { s.embedder.Store(e) }

// textEmbedder returns the embedder SetEmbedder set, or nil.
func (s *Store) textEmbedder() *Embedder { return s.embedder.Load() }

// embedStamp is the embedder an operation makes or looks up vectors with, and
// the store's vector generation (vecGen) when it began. A nil stamp is no
// embedder.
type embedStamp struct {
	emb *Embedder
	gen uint64
}

// stampEmbed returns the stamp for an operation that starts now.
func (s *Store) stampEmbed() *embedStamp {
	gen := s.vecGen.Load()
	return &embedStamp{emb: s.textEmbedder(), gen: gen}
}

// embedder returns st's embedder, nil for a nil stamp.
func (st *embedStamp) embedder() *Embedder {
	if st == nil {
		return nil
	}
	return st.emb
}

// vectorsCurrent takes vecMu shared and reports whether the vectors about to be
// written, made or looked up under st, are still valid: the store's embedder is
// still st's, and no drop ran since st was taken. The caller writes the vectors
// only when they are, and calls the returned unlock after the write commits.
func (s *Store) vectorsCurrent(st *embedStamp) (current bool, unlock func()) {
	s.vecMu.RLock()
	if st == nil {
		return s.textEmbedder() == nil, s.vecMu.RUnlock
	}
	return s.textEmbedder() == st.emb && s.vecGen.Load() == st.gen, s.vecMu.RUnlock
}

// SetIdentifier enables document identity: each ingested document is captioned,
// summarised and typed by the model (identity.go), and the summary is indexed.
// nil disables it — an ingest then leaves whatever identity the document already
// had, because a caption is not invalidated by re-reading the same file.
func (s *Store) SetIdentifier(id *Identifier) { s.identifier.Store(id) }

// identity returns the identifier SetIdentifier set, or nil.
func (s *Store) identity() *Identifier { return s.identifier.Load() }

// SetImageEmbedder enables IMAGE embeddings for figures (a CLIP-style tower):
// each figure is embedded from its image rather than its description. nil (the
// default) → figures embed their description with the text embedder instead.
func (s *Store) SetImageEmbedder(ie ImageEmbedder) { s.imageEmbedder = ie }

// schema is the whole index: metadata tables + an FTS5 mirror kept in sync by
// triggers (external-content pattern). The embedded sql/schema.sql is the SAME
// file sqlc reads for codegen — one source of truth, no drift. Every statement
// is IF NOT EXISTS, so re-applying on each Open is a no-op on an existing index.
//
//go:embed sql/schema.sql
var schema string

// Open opens (creating if needed) a raglit index at path. Use ":memory:" for a
// throwaway index (tests). foreign_keys is ON so a document delete cascades to
// its fragments; WAL keeps concurrent readers unblocked during ingest.
// AttachmentDirFor is where this index stores files extracted out of the archive
// at archivePath. Empty when the store has no home (":memory:", a bare Open),
// which is the one case extraction cannot run.
func (s *Store) AttachmentDirFor(archivePath string) string {
	if !s.withHome {
		return ""
	}
	return s.home.AttachmentDir(archivePath)
}

// TranscriptDirFor is where this index stores the transcript and machine
// reading of the recording at mediaPath. Empty when the store has no home, the
// same case AttachmentDirFor cannot serve — an in-memory index has nowhere to
// put a sidecar, and the caller records that as a skipped stage rather than a
// failure.
func (s *Store) TranscriptDirFor(mediaPath string) string {
	if !s.withHome {
		return ""
	}
	return s.home.TranscriptDir(mediaPath)
}

// LegacyAttachmentDirFor is the corpus sidecar an archive's attachments used to
// be written to, for readers that must work before the migration has run.
func (s *Store) LegacyAttachmentDirFor(archivePath string) string {
	return LegacyAttachmentDir(archivePath)
}

// SetExtractEmailAttachments turns mail-archive attachment extraction on.
func (s *Store) SetExtractEmailAttachments(v bool) { s.extractEmailAttachments = v }

func Open(path string) (*Store, error) {
	// foreign_keys is set in the DSN, NOT by db.Exec after opening.
	//
	// A PRAGMA is per-CONNECTION and database/sql keeps a POOL. Executing it once
	// after Open sets it on whichever connection happened to serve that call;
	// every connection the pool opens later — under concurrency, which ingest is
	// — starts with foreign_keys OFF. So ON DELETE CASCADE fired or did not
	// depending on which connection a statement landed on, and nothing about that
	// is deterministic or visible.
	//
	// What it cost: re-ingesting a document in an --embed index failed with
	// "UNIQUE constraint failed: fragment_vectors.fragment_id". commitDoc deletes
	// the document's fragments and relies on the cascade to take their vectors
	// with them; on a connection without the pragma the vectors survived, sqlite
	// reused the freed fragment rowid, and the new vector collided with the
	// orphan. Which made `--fresh` — the escape hatch for a bad read — the one
	// operation that could not be retried.
	//
	// busy_timeout rides the same DSN, and for a related reason: the daemon now
	// has more than one writer in the same index — the ingest worker and the
	// captioning worker — and a writer that arrives while another holds the lock
	// gets SQLITE_BUSY immediately unless told to wait. Thirty seconds is far
	// past any write here, all of which are short — a holder is only that long
	// on the lock when the OS deschedules it under parallel load (the whole
	// suite's tests running at once), and the stress tests at the tail of the
	// package are exactly that.
	//
	// _txlock=immediate makes every db.Begin a BEGIN IMMEDIATE, which takes the
	// write lock first and waits for it under busy_timeout. A deferred BEGIN
	// can read before its first write without any SELECT in the code: the
	// prepare of a statement that reaches a virtual table connects that table
	// on a connection that has not yet, and FTS5's connect reads its config
	// table. A delete from documents reaches fragments_fts through the cascade
	// and the fragments_ad trigger. That read opens a read transaction, and
	// SQLite runs the busy handler only for a connection with no transaction,
	// so the write then failed with SQLITE_BUSY at once whenever another
	// connection held the write lock. Every transaction here writes.
	//
	// synchronous=NORMAL rides the DSN for exactly the per-connection reason
	// foreign_keys does. WAL's default is FULL: every commit fsyncs the log,
	// and the suite and ingest paid it — an uncached ./... at 252 s wall, the
	// same suite at 108 s with the index on tmpfs, and 2.4 s of
	// TestAuth_AdminToken's 2.6 s in modernc's _unixSync under _vdbeCommit.
	// NORMAL is SQLite-documented as safe from corruption in WAL: a power loss
	// loses the last few commits, not the file. This index is rebuildable from
	// its source documents, so a lost commit is a re-ingest, not data loss.
	// (The owner chose this over test-only tmpfs: open question
	// x_1m7fnvyb0cd68cd16y1ahe, answer 1, 2026-11-16.)
	dsn := path
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	dsn += sep + "_pragma=foreign_keys(1)&_pragma=busy_timeout(30000)&_pragma=synchronous(1)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// An in-memory index is PER CONNECTION: the pool opening a second one does
	// not find the first one's tables, it creates an empty database and answers
	// "no such table". That is invisible until something uses the store from more
	// than one goroutine — which the captioning worker does — so an in-memory
	// store is pinned to a single connection rather than left to fail later, in a
	// test, as a missing table nobody wrote a migration for.
	if strings.Contains(path, ":memory:") {
		db.SetMaxOpenConns(1)
	}
	// journal_mode is a DATABASE property, not a connection one — it persists in
	// the file — so setting it once here is correct and it stays correct.
	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		db.Close()
		return nil, fmt.Errorf("raglit: PRAGMA journal_mode=WAL: %w", err)
	}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("raglit: schema: %w", err)
	}
	if err := migrate(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("raglit: migrate: %w", err)
	}
	if err := reclaimOrphanedJobs(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("raglit: reclaim: %w", err)
	}
	return &Store{db: db, q: gen.New(db), path: path}, nil
}

// reclaimOrphanedJobs aborts 'running' jobs whose owning process is gone.
//
// A job row records the state of work, but the work lives in a process, and the
// two part company the moment that process is killed: the row still says
// 'running' and `raglit status` still reports it in flight, with a stale ETA,
// forever. Three such rows survived a full daemon restart here and read as busy
// while the queue was in fact idle — which is worse than an error, because an
// error is something you go look at.
//
// Aborted rather than requeued, deliberately. A job that died mid-ingest may
// have been killed BY the document (an OOM on a huge scan), so silently retrying
// it on every daemon start is a crash loop. 'error' is visible, and `RetryJob`
// already accepts it, so requeueing stays a decision someone makes.
//
// Own-pid rows are left alone so a running daemon reopening its own index does
// not abort its own live work.
func reclaimOrphanedJobs(db *sql.DB) error {
	rows, err := db.Query(`SELECT id, owner_pid FROM ingest_jobs WHERE state='running'`)
	if err != nil {
		return err
	}
	type orphan struct{ id, pid int64 }
	var orphans []orphan
	self := int64(os.Getpid())
	for rows.Next() {
		var o orphan
		if err := rows.Scan(&o.id, &o.pid); err != nil {
			rows.Close()
			return err
		}
		if o.pid == self || processAlive(o.pid) {
			continue
		}
		orphans = append(orphans, o)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	now := time.Now().UnixNano()
	for _, o := range orphans {
		// pid 0 predates this column: the owner is unknown but provably not us.
		msg := fmt.Sprintf("aborted — worker pid %d is gone (job was left 'running')", o.pid)
		if o.pid == 0 {
			msg = "aborted — left 'running' by a process that exited before job ownership was recorded"
		}
		if _, err := db.Exec(
			`UPDATE ingest_jobs SET state='error', error=?, finished_at=? WHERE id=? AND state='running'`,
			msg, now, o.id); err != nil {
			return err
		}
	}
	return nil
}

// processAlive reports whether a pid is a live process. Signal 0 performs the
// existence and permission checks without delivering anything.
func processAlive(pid int64) bool {
	if pid <= 0 {
		return false
	}
	p, err := os.FindProcess(int(pid))
	if err != nil {
		return false
	}
	return p.Signal(syscall.Signal(0)) == nil
}

// migrate applies additive schema changes that CREATE TABLE IF NOT EXISTS can't
// (new columns on existing tables). Each step is idempotent: it checks for the
// column first, so a fresh DB (already carrying the column from schema) and an
// old DB converge without error.
func migrate(db *sql.DB) error {
	cols := []struct{ table, col, def string }{
		{"ingest_jobs", "mode", "TEXT NOT NULL DEFAULT ''"},
		{"documents", "content_hash", "TEXT NOT NULL DEFAULT ''"},
		{"documents", "frag_mode", "TEXT NOT NULL DEFAULT ''"},
		{"documents", "frag_recipe", "TEXT NOT NULL DEFAULT ''"},
		{"fragments", "start_off", "INTEGER NOT NULL DEFAULT 0"},
		{"fragments", "end_off", "INTEGER NOT NULL DEFAULT 0"},
		{"fragments", "page_spans", "TEXT NOT NULL DEFAULT ''"},
		{"ingest_jobs", "owner_pid", "INTEGER NOT NULL DEFAULT 0"},
		// --fresh: re-read this document even if nothing about it changed.
		//
		// Added as a raw ALTER with no generated query, because `sqlc generate`
		// was corrupting the SQL text of every other query at the time. That was
		// never a property of sqlc: it is the rune/byte offset bug our fork
		// fixes, and it only fired because a comment held a multibyte character.
		// Codegen works — use `make generate`, never a bare `sqlc generate`.
		{"ingest_jobs", "fresh", "INTEGER NOT NULL DEFAULT 0"},
		// Scheduling lane (lane.go). An index that predates it has rows with an
		// empty lane, which no lane claims — backfilled by BackfillLanes, which
		// the daemon runs per index at startup.
		{"ingest_jobs", "lane", "TEXT NOT NULL DEFAULT ''"},
		{"page_readings", "note", "TEXT NOT NULL DEFAULT ''"},
		// Document identity (identity.go). An index that predates these reads as
		// "no caption yet", which is what `raglit identify` looks for.
		{"documents", "gen_name", "TEXT NOT NULL DEFAULT ''"},
		{"documents", "gen_summary", "TEXT NOT NULL DEFAULT ''"},
		{"documents", "gen_kind", "TEXT NOT NULL DEFAULT ''"},
		{"documents", "gen_source", "TEXT NOT NULL DEFAULT ''"},
		{"documents", "gen_model", "TEXT NOT NULL DEFAULT ''"},
		{"documents", "gen_at", "INTEGER NOT NULL DEFAULT 0"},
		{"documents", "gen_text_hash", "TEXT NOT NULL DEFAULT ''"},
		{"documents", "gen_content_tags", "TEXT NOT NULL DEFAULT ''"},
		{"documents", "gen_role_tags", "TEXT NOT NULL DEFAULT ''"},
		{"identity_jobs", "mode", "TEXT NOT NULL DEFAULT 'identity'"},
		{"documents", "gen_doc_type", "TEXT NOT NULL DEFAULT ''"},
		{"doc_fields", "type_hash", "TEXT NOT NULL DEFAULT ''"},
		{"fragments", "origin", "TEXT NOT NULL DEFAULT ''"},
		// Which reader produced a reading (pagereadings.go). An index that
		// predates these has readings whose engine is simply unknown, which is
		// the truth about them.
		{"page_readings", "engine", "TEXT NOT NULL DEFAULT ''"},
		{"page_readings", "model", "TEXT NOT NULL DEFAULT ''"},
		// The ocr_strategy the read was made under (pagereadings.go). An index
		// that predates it has readings whose strategy is unknown, which is
		// the truth about them.
		{"page_readings", "strategy", "TEXT NOT NULL DEFAULT ''"},
		// The content_hash stamped on a person-made reading retained by
		// DeleteDocument (branch.go). An index that predates it has no
		// retained readings, which is what '' says.
		{"page_readings", "content_hash", "TEXT NOT NULL DEFAULT ''"},
		{"ocr_pages", "model", "TEXT NOT NULL DEFAULT ''"},
		{"ocr_pages", "dpi", "INTEGER NOT NULL DEFAULT 0"},
		// A reading holds its own content, so nothing has to be written beside a
		// document for it to exist (readings.go).
		{"readings", "text", "TEXT NOT NULL DEFAULT ''"},
		{"readings", "data", "TEXT NOT NULL DEFAULT ''"},
		{"readings", "ruled", "TEXT NOT NULL DEFAULT ''"},
		{"readings", "describes", "INTEGER NOT NULL DEFAULT 0"},
		{"readings", "described_pct", "INTEGER NOT NULL DEFAULT 0"},
		// How much of a page a model described rather than transcribed, measured
		// at ingest because that is the only moment the evidence exists.
		{"ocr_pages", "text_chars", "INTEGER NOT NULL DEFAULT 0"},
		{"ocr_pages", "described_chars", "INTEGER NOT NULL DEFAULT 0"},
		// The source file's size and modified time (srcstat.go), for the
		// Documents tree. 0 is unknown: a URL, an upload, or a file gone.
		{"documents", "src_size", "INTEGER NOT NULL DEFAULT 0"},
		{"documents", "src_mtime", "INTEGER NOT NULL DEFAULT 0"},
		// The modified time (ns) of the bytes last read, for IndexTree's stat
		// skip (srcstat.go). 0 is "hash it".
		{"documents", "src_mtime_ns", "INTEGER NOT NULL DEFAULT 0"},
		// Caller-owned tags (tags.go). An index that predates the column has no
		// caller tags, which is what '' says.
		{"documents", "tags", "TEXT NOT NULL DEFAULT ''"},
		// Line span, symbol path and stable id (R8). An index that predates them
		// has 0/0 lines and no symbol, which is "unknown"; its content ids are
		// backfilled below.
		{"fragments", "start_line", "INTEGER NOT NULL DEFAULT 0"},
		{"fragments", "end_line", "INTEGER NOT NULL DEFAULT 0"},
		{"fragments", "symbol", "TEXT NOT NULL DEFAULT ''"},
		{"fragments", "content_id", "TEXT NOT NULL DEFAULT ''"},
		// The key vector reuse looks up (R12a, reuse.go). Backfilled below with
		// the content ids.
		{"fragments", "text_key", "TEXT NOT NULL DEFAULT ''"},
		// References for origin='question' fragments (see schema.sql). An
		// index that predates the column has no question fragments, which
		// is what '' says.
		{"fragments", "refs", "TEXT NOT NULL DEFAULT ''"},
		// LLM token spend of the finished run (tokentally.go). 0/0 means "no
		// usage reported", which the savings report reports as a proxy estimate;
		// token_estimated=1 marks a count that was partly estimated.
		{"ingest_jobs", "token_input", "INTEGER NOT NULL DEFAULT 0"},
		{"ingest_jobs", "token_output", "INTEGER NOT NULL DEFAULT 0"},
		{"ingest_jobs", "token_estimated", "INTEGER NOT NULL DEFAULT 0"},
	}
	for _, c := range cols {
		has, err := hasColumn(db, c.table, c.col)
		if err != nil {
			return err
		}
		if !has {
			if _, err := db.Exec(fmt.Sprintf(`ALTER TABLE %s ADD COLUMN %s %s`, c.table, c.col, c.def)); err != nil {
				return err
			}
		}
	}
	// Indexes over MIGRATED columns belong here, after the ALTERs, and never in
	// schema.sql.
	//
	// schema.sql runs first on every open, and on an existing database its
	// CREATE TABLE IF NOT EXISTS is a no-op — so a column added by migration does
	// not exist yet when that file is applied, and an index naming one fails the
	// entire schema apply. Put there, this index took down every daemon with an
	// existing index: `schema: SQL logic error: no such column: lane`, on repeat,
	// because the failure is at open and systemd restarts it.
	//
	// This is the exact shape of the claim each lane makes (queue.go).
	if _, err := db.Exec(
		`CREATE INDEX IF NOT EXISTS ingest_jobs_lane ON ingest_jobs(state, lane, id)`); err != nil {
		return err
	}
	// FragmentExists, and the backfill's search for fragments still owing an id.
	if _, err := db.Exec(
		`CREATE INDEX IF NOT EXISTS fragments_content ON fragments(content_id)`); err != nil {
		return err
	}
	// Vector reuse's lookup by text, and the backfill's search for fragments
	// still owing a key.
	if _, err := db.Exec(
		`CREATE INDEX IF NOT EXISTS fragments_text_key ON fragments(text_key)`); err != nil {
		return err
	}
	// The FTS update trigger fires on text only (schema.sql). An index made
	// before that has one that fires on every update, which would rewrite the
	// FTS row of each fragment the content-id backfill touches.
	var auSQL string
	if err := db.QueryRow(
		`SELECT sql FROM sqlite_master WHERE type='trigger' AND name='fragments_au'`).Scan(&auSQL); err != nil {
		return err
	}
	if !strings.Contains(auSQL, "UPDATE OF text") {
		if _, err := db.Exec(`DROP TRIGGER fragments_au;
CREATE TRIGGER fragments_au AFTER UPDATE OF text ON fragments BEGIN
  INSERT INTO fragments_fts(fragments_fts, rowid, text) VALUES ('delete', old.id, old.text);
  INSERT INTO fragments_fts(rowid, text) VALUES (new.id, new.text);
END;`); err != nil {
			return err
		}
	}
	if err := backfillContentIDs(db); err != nil {
		return fmt.Errorf("content id and text key backfill: %w", err)
	}
	// Captions handed in with a document, held until its ingest commits
	// (Store.SupplyIdentity). Raw SQL, like the column ALTERs above.
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS supplied_identities (
		path     TEXT PRIMARY KEY,
		identity TEXT NOT NULL
	)`); err != nil {
		return err
	}
	// Tags set on a path before its first ingest commits (Store.SetTags), held
	// until that commit applies them, the way supplied_identities is.
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS pending_tags (
		path TEXT PRIMARY KEY,
		tags TEXT NOT NULL
	)`); err != nil {
		return err
	}
	// A branch's stat for a document it shows from its parent (srcstat.go).
	// Raw SQL, like the tables above.
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS branch_stats (
		path         TEXT PRIMARY KEY,
		hash         TEXT NOT NULL,
		src_size     INTEGER NOT NULL,
		src_mtime_ns INTEGER NOT NULL
	)`); err != nil {
		return err
	}
	// A proposed content-tag merge awaiting a person's ruling (tagproposals.go).
	// Raw SQL, like the tables above.
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS tag_merge_proposals (
		id        INTEGER PRIMARY KEY,
		a         TEXT NOT NULL,
		b         TEXT NOT NULL,
		rationale TEXT NOT NULL DEFAULT '',
		source    TEXT NOT NULL DEFAULT '',
		status    TEXT NOT NULL DEFAULT 'pending',
		at        INTEGER NOT NULL,
		result    TEXT NOT NULL DEFAULT '',
		UNIQUE(a, b)
	)`); err != nil {
		return err
	}
	// Files whose last ingest failed, with the hash of the bytes that failed
	// (failedsources.go). Raw SQL, like the tables above.
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS failed_sources (
		path  TEXT PRIMARY KEY,
		hash  TEXT NOT NULL,
		at    INTEGER NOT NULL,
		error TEXT NOT NULL DEFAULT '',
		attempts INTEGER NOT NULL DEFAULT 1,
		kind  TEXT NOT NULL DEFAULT 'transient'
	)`); err != nil {
		return err
	}
	if has, err := hasColumn(db, "failed_sources", "attempts"); err != nil {
		return err
	} else if !has {
		if _, err := db.Exec(`ALTER TABLE failed_sources ADD COLUMN attempts INTEGER NOT NULL DEFAULT 1`); err != nil {
			return err
		}
	}
	// The failure's kind (failedsources.go). A row from before the column was
	// recorded when no failure was final: transient.
	if has, err := hasColumn(db, "failed_sources", "kind"); err != nil {
		return err
	} else if !has {
		if _, err := db.Exec(`ALTER TABLE failed_sources ADD COLUMN kind TEXT NOT NULL DEFAULT 'transient'`); err != nil {
			return err
		}
	}
	// Kinds gained families (captionprofile.go): a kind stored before that is a
	// bare legal term, "court filing" → "legal:court-filing". Idempotent — a
	// kind with a family is left alone.
	if _, err := db.Exec(
		`UPDATE documents SET gen_kind = 'legal:' || REPLACE(LOWER(TRIM(gen_kind)), ' ', '-')
		  WHERE TRIM(gen_kind) <> '' AND INSTR(gen_kind, ':') = 0`); err != nil {
		return err
	}
	return nil
}

// hasColumn reports whether table has a column named col.
func hasColumn(db *sql.DB, table, col string) (bool, error) {
	rows, err := db.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return false, err
		}
		if name == col {
			return true, nil
		}
	}
	return false, rows.Err()
}

// OpenHome opens the home's primary ("default") index. Use Open for a raw path
// or an in-memory test index; OpenIndex for a named index within the home.
func OpenHome(home Home) (*Store, error) {
	return OpenIndex(home, "default")
}

// OpenIndex opens a NAMED index within a home (sharing its originals/pages), so
// one home can hold several indexes. "default" (or "") is the home's primary
// index.sqlite; any other name is index-<name>.sqlite. Created if absent.
// Ingesting a doc whose Path is a real file copies it into <home>/originals/.
func OpenIndex(home Home, name string) (*Store, error) {
	if err := home.Ensure(); err != nil {
		return nil, err
	}
	s, err := Open(home.indexPath(name))
	if err != nil {
		return nil, err
	}
	s.home = home
	s.withHome = true
	if name == "" {
		name = "default"
	}
	s.indexName = name
	// Config decides the sidecars raglit may write into the corpus — the
	// transcription and the attachment directory — per index if it says so and
	// project-wide otherwise. Read here because this is where a Store learns which
	// home and index it is — the flag existed and was never consulted, which is
	// the same silent gap that made three earlier fixes no-ops.
	if cfg, _, err := LoadConfig(home); err == nil {
		s.extractEmailAttachments = cfg.ExtractEmailAttachments
		if ic, ok := cfg.Indexes[s.indexName]; ok {
			if ic.ExtractEmailAttachments {
				s.extractEmailAttachments = true
			}
		}
	}
	return s, nil
}

// IndexName returns this store's name within its home ("default" for the
// primary index, the given name for a named index). Empty for a store opened
// with a bare path (no home): such a store has no per-index config to resolve
// against.
func (s *Store) IndexName() string { return s.indexName }

// Close releases the underlying database.
func (s *Store) Close() error {
	err := s.db.Close()
	if s.ownedParent != nil {
		err = errors.Join(err, s.ownedParent.Close())
	}
	return err
}

// Fragment is one indexable unit at the document:page:fragment grain.
type Fragment struct {
	Page int    // 1-based page number (0 for pageless sources like plain text)
	Ord  int    // fragment order within the page
	Text string // the searchable text
	// StartLine and EndLine are the half-open [StartLine, EndLine) 1-based line
	// span of Text in the source, 0/0 for unknown. Stored as given.
	StartLine, EndLine int
	// Symbol is the dotted symbol path the fragment is ("Server.Start"), empty
	// for none. It is part of the fragment's content id.
	Symbol string
}

// Document is a source doc plus its fragments. Path is the unique key.
type Document struct {
	Path      string
	Title     string
	Fragments []Fragment
}

// Ingest upserts a document and (re)indexes its fragments in one transaction.
// Re-ingesting the same Path is idempotent: the doc's old fragments are dropped
// and replaced, so re-running an index over a changed file converges rather
// than duplicating. Empty-text fragments are skipped.
func (s *Store) Ingest(ctx context.Context, doc Document) error {
	if doc.Path == "" {
		return fmt.Errorf("raglit: ingest: empty path")
	}
	// Stored vectors for this text, looked up before the transaction below
	// deletes this document's fragments and their vectors with them (R12a,
	// reuse.go). Only the misses are embedded after the commit.
	st := s.stampEmbed()
	emb := st.emb
	var have map[string][]float32
	if emb != nil {
		var keys []string
		for _, f := range doc.Fragments {
			keys = append(keys, textKey(f.Text))
		}
		var err error
		if have, err = s.reusableVectors(ctx, emb, keys); err != nil {
			return fmt.Errorf("raglit: reuse vectors: %w", err)
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	q := gq(tx)

	docID, err := q.UpsertDocument(ctx, gen.UpsertDocumentParams{Path: doc.Path, Title: doc.Title, AddedAt: time.Now().UnixNano()})
	if err != nil {
		return fmt.Errorf("raglit: upsert document: %w", err)
	}
	// Tags the caller set before this path had a document (SetTags).
	if err := applyPendingTags(ctx, tx, doc.Path, docID); err != nil {
		return fmt.Errorf("raglit: pending tags: %w", err)
	}
	// Replace-on-reingest: drop old fragments (triggers clean the fts mirror;
	// FK cascade drops their vectors).
	if err := q.DeleteFragmentsByDoc(ctx, docID); err != nil {
		return fmt.Errorf("raglit: clear fragments: %w", err)
	}
	type frag struct {
		id   int64
		text string
	}
	var frags []frag
	var unreadable int
	for _, f := range doc.Fragments {
		if strings.TrimSpace(f.Text) == "" {
			continue
		}
		// A PAGE WE COULD NOT READ IS NOT A PAGE THAT SAYS NOTHING, and storing the
		// bytes conflates them. A failed image extraction hands back raw JPEG, and
		// writing that into `fragments` makes it searchable text: it will never
		// match a real quotation, so a citation to that page reports ABSENT — "the
		// document does not say this" — when the truth is that nobody could read
		// it. Downstream models that distinction (kgraph reports `unreadable`
		// separately for exactly this reason) and cannot apply it to bytes we
		// claimed were text.
		//
		// Found in a live corpus: a 2008 survey supporting six facts had page 1
		// stored as `(\xff\xd8 (\xff\xd8 …`, and a query over the index crashed
		// decoding it.
		if !isReadableText(f.Text) {
			unreadable++
			continue
		}
		id, err := q.InsertFragment(ctx, gen.InsertFragmentParams{DocID: docID, Page: int64(f.Page), Ord: int64(f.Ord), Text: f.Text,
			StartLine: int64(f.StartLine), EndLine: int64(f.EndLine), Symbol: f.Symbol})
		if err != nil {
			return fmt.Errorf("raglit: insert fragment: %w", err)
		}
		frags = append(frags, frag{id, f.Text})
	}
	if unreadable > 0 {
		// REPORTED, not silent. Skipping is the right storage decision and a
		// silent skip is not: a document that lost half its pages to a failed
		// extraction looks identical to a short one.
		fmt.Fprintf(os.Stderr, "raglit: %d page(s) of %s produced bytes rather than text "+
			"and were NOT stored — the pages are unreadable, not empty; re-index to retry "+
			"the extraction\n", unreadable, doc.Path)
	}
	if _, err := setContentIDs(ctx, tx, docID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}

	// Vector tier (opt-in): embed the fresh fragments and store their vectors.
	// Done AFTER commit so the network round-trip doesn't hold the write tx.
	// Stored vectors are copied rather than embedded again (embedMisses).
	if emb != nil && len(frags) > 0 {
		texts := make([]string, len(frags))
		for i, f := range frags {
			texts[i] = f.text
		}
		vecs, _, _, err := embedMisses(s.withActivity(ctx), emb, texts, have)
		if err != nil {
			return fmt.Errorf("raglit: embed fragments: %w", err)
		}
		current, unlock := s.vectorsCurrent(st)
		defer unlock()
		if !current {
			// A reembed replaced the embedder or dropped the vectors during
			// the call: these vectors are in the old space, or copies of
			// dropped ones. The fragments stay without one, for the reembed's
			// backfill.
			return nil
		}
		vtx, err := s.db.Begin()
		if err != nil {
			return err
		}
		defer vtx.Rollback() //nolint:errcheck
		vq := gq(vtx)
		for i, f := range frags {
			if i >= len(vecs) {
				break
			}
			if vecs[i] == nil {
				continue
			}
			if err := vq.InsertVector(ctx, gen.InsertVectorParams{FragmentID: f.id, Dim: int64(len(vecs[i])), Vec: encodeVec(vecs[i])}); err != nil {
				return fmt.Errorf("raglit: store vector: %w", err)
			}
		}
		if err := vtx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// IngestPDF pagifies an image/scanned PDF and indexes it via LLM segmentation:
// the vision model (ocr's client) reads each page image and carves coherent
// fragments, with open fragments stitched across page boundaries and vectors
// embedded concurrently. Page images are written under the home's pages/ dir
// when the store has a home, else a temp dir. Returns the number of fragments
// indexed.
func (s *Store) IngestPDF(ctx context.Context, ocr *OCR, pdfPath string) (int, error) {
	n, _, err := s.ingestPDF(ctx, nil, ocr, pdfPath, pdfPath, filepath.Base(pdfPath), FragConfig{}, nil)
	return n, err
}

// ingestPDF is IngestPDF with the document identity (docPath, title) decoupled
// from the file on disk (filePath) — so a queued URL job can process a temp file
// while keeping the URL as the stable document key. sl records the extract stage
// (and the downstream ocr/segment/embed/commit stages via ingestUnits).
// sg is the segmenter to use; nil means "build one on the OCR client", which is
// what this always did. Passed in rather than derived because the segmenter's
// model is separately configurable — deriving it here is exactly how a
// configured segment model got silently ignored on the path every PDF takes.
func (s *Store) ingestPDF(ctx context.Context, sg *Segmenter, ocr *OCR, docPath, filePath, title string, fc FragConfig, sl *StageLog) (int, string, error) {
	// Per-page hybrid: text-layer pages become text units (free, exact), scanned
	// pages become image units for the OCR path. Replaces the old Pagify-only path,
	// which saw no text layer and failed on born-digital PDFs (ErrNoPageImages).
	units, err := pdfUnits(ctx, filePath, ocr != nil, cheapOf(ocr), renderOf(ocr))
	if err != nil {
		sl.Fail("extract", "pdf", err)
		return 0, "", err
	}
	imgPages := 0
	for _, u := range units {
		if u.isImage() {
			imgPages++
		}
	}
	sl.Done("extract", "pdf", fmt.Sprintf("%d page(s): %d text-layer, %d scanned", len(units), len(units)-imgPages, imgPages))
	if sg == nil && ocr != nil {
		sg = NewSegmenter(ocr.Client)
	}
	return s.ingestUnits(ctx, sg, ocr, docPath, title, units, fc, sl)
}

// QuestionRef is one reference from an origin='question' fragment to the
// document fragment that answers it: page/ord locate the fragment, and
// Quote (optional) is a short span quoted from it so a person can check the
// reference against the page. Stored as JSON in fragments.refs, never in
// the fragment's searchable text.
type QuestionRef struct {
	Page  int    `json:"page"`
	Ord   int    `json:"ord"`
	Quote string `json:"quote,omitempty"`
}

// fragOriginQuestion marks a fragment holding a generated question the
// document answers. Like origin='identity', it is machine-written: ranked
// with the document's own text, never reassembled into it.
const fragOriginQuestion = "question"

// marshalQuestionRefs encodes refs for the fragments.refs column; an empty
// set encodes as ” (the column's default for every non-question fragment).
func marshalQuestionRefs(refs []QuestionRef) (string, error) {
	if len(refs) == 0 {
		return "", nil
	}
	b, err := json.Marshal(refs)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// parseQuestionRefs decodes fragments.refs; ” (and malformed JSON) yields
// nil, so a plain fragment simply has no Refs.
func parseQuestionRefs(s string) []QuestionRef {
	if s == "" {
		return nil
	}
	var refs []QuestionRef
	if err := json.Unmarshal([]byte(s), &refs); err != nil {
		return nil
	}
	return refs
}

// Hit is one BM25-ranked fragment. Score is normalized so HIGHER is better
// (the opposite of SQLite's raw bm25(), which returns more-negative for better
// matches) — matching agentkit's DocHit.Score convention.
type Hit struct {
	ID    int64 // fragment id (stable key for fusing rankings)
	Path  string
	Title string
	Page  int
	Ord   int
	Text  string
	Score float64
	// StartLine and EndLine are the fragment's half-open 1-based line span in
	// its source, 0/0 when unknown (llm-seg, a paged document, an older index).
	StartLine, EndLine int
	// Symbol is the fragment's dotted symbol path, empty for none.
	Symbol string
	// ContentID is the fragment's stable id (contentid.go): the same across a
	// re-ingest of unchanged text, unlike ID. See Store.FragmentExists.
	ContentID string
	// Origin is empty for the document's own words, and names what a machine
	// made otherwise: "identity" for a generated caption/summary (identity.go),
	// "described" for a model's account of an IMAGE (indextext.go) — the 700
	// words chandra writes about a photograph, naming a car's make and its
	// licence plate, none of which anybody wrote down.
	//
	// These rank in the same list on purpose: a summary is how a document whose
	// body never says "purchase and sale agreement" becomes findable by that
	// query, and a description is the only way a photograph is findable at all.
	// But they are a machine's words, so every renderer says so and nothing
	// quotes from them.
	Origin string
	// Refs are the references an origin='question' fragment carries to the
	// document fragments it is answered from (see QuestionRef). Nil for
	// every other fragment.
	Refs []QuestionRef
	// Trust is how far the text of this hit can be relied on, and about WHAT.
	// Nil when nothing is recorded about how the document was read, which is not
	// a claim of reliability — see HitTrust.
	Trust *HitTrust
	// Similarity is the cosine of the query and fragment vectors, set on a hit
	// a vector search ranked. Nil when the vector side did not rank it (bm25,
	// or a hybrid hit outside the vector pool). Score in hybrid is a fused
	// rank, so a fixed cut-off reads this instead.
	Similarity *float64
	// Matched is the distinct query terms the fragment contains, in query
	// order, and QueryTerms how many terms the query had after stopwords. A
	// long query matched on one word is a weak hit whatever its bm25.
	Matched    []string
	QueryTerms int
	// fromFile: the document was read from a source by the ingest pipeline,
	// so a missing file means it is prunable (prune.go).
	fromFile bool
}

// HitTrust is the caveat a search result carries: what produced this text, and
// what a person has ruled on.
//
// A ranked list presents every row in the same shape, and the shape reads as
// "the document says this". For most rows that is right. For others the sentence
// was written by a model looking at a picture, and the two are indistinguishable
// once they are excerpts in a panel.
//
// Origin already marks the clear-cut case, but only when EVERY page a fragment
// touches is ≥90% description — so a survey sheet measured at 88%, whose entire
// indexed text is a model's account of a map down to which annotation arrow is
// which colour, comes back with an empty Origin and reads as the record. That is
// the case this exists for, and it is one bind away from deriving backing in
// caselit.
//
// Reported, never enforced. Nothing here decides that a hit may not be used —
// that is a person's ruling, and presenting a confidence as a verdict would be
// the same mistake as presenting rank as authority.
type HitTrust struct {
	// Method is what produced the text: text-layer, vision-ocr, oidio-asr…
	Method string `json:"method,omitempty"`
	// Level is machine, adapted or attested — whether a person has been through it.
	Level string `json:"level,omitempty"`
	// DescribedPct is how much of the DOCUMENT is a model's description rather
	// than a transcription, or DescribedUnmeasured when it cannot be known.
	DescribedPct int `json:"described_pct,omitempty"`
	// Facets is the per-facet confidence: text, speaker, layout, subject. A facet
	// that is absent is NOT claimed rather than distrusted.
	Facets map[string]Confidence `json:"facets,omitempty"`
	// Summary renders Facets weakest-first for a reader ("subject 80%", "text 90%").
	Summary []string `json:"summary,omitempty"`
	// RuledBy is the person who ruled, when one has.
	RuledBy string `json:"ruled_by,omitempty"`
}

// Caveat is the caution for THIS hit: the fragment first, then the document.
//
// Two levels, because a reader reads a FRAGMENT and the document-level number
// can be honestly small while the excerpt in front of them is entirely a
// model's. Measured on this corpus: a 2002 record of survey scores 3% described
// — correctly, it is a transcribed sheet with one figure on it — and the top
// excerpt a survey query returns from it is
// `[FIGURE: Section map showing grid lines and section number 6]`, which is
// nobody's words. A document-level caveat alone stays silent there.
func (h Hit) Caveat() string {
	// The fragment's own origin, when the pipeline marked it: a page that was
	// essentially all description. Strongest signal available and it needs no
	// guessing.
	if h.Origin == FragOriginDescribed {
		return "this passage is a model's DESCRIPTION of an image — nobody wrote these words"
	}
	if h.Origin == FragOriginFrontmatter {
		return "this passage is the document's YAML frontmatter (metadata), not its body"
	}
	if h.Origin == fragOriginQuestion {
		// A generated question ranks with the document's own text, but it
		// is a machine's question, not the document's words. Name the
		// cited source passage (Refs carries all of them) so the reader
		// checks the answer there, not in the question.
		if len(h.Refs) > 0 {
			r := h.Refs[0]
			if len(h.Refs) > 1 {
				return fmt.Sprintf("this hit is a generated QUESTION — machine-written, not the document's words; check the cited passage (page %d, ord %d, and %d more)", r.Page, r.Ord, len(h.Refs)-1)
			}
			return fmt.Sprintf("this hit is a generated QUESTION — machine-written, not the document's words; check the cited passage (page %d, ord %d)", r.Page, r.Ord)
		}
		return "this hit is a generated QUESTION — machine-written, not the document's words, and it cites no passage"
	}
	// Otherwise, whether THIS text is a figure marker rather than transcription.
	// Only when the marker is most of it: a marker inside a page of real
	// transcription is a figure in a document, not a description of one.
	if n := len(strings.TrimSpace(FlattenForIndex(h.Text))); n > 0 {
		described := 0
		for _, m := range figureRE.FindAllString(h.Text, -1) {
			described += len(strings.TrimSpace(m))
		}
		if float64(described)/float64(n) >= describedPageThreshold {
			return "this passage is a figure DESCRIPTION written by a model, not text off the page"
		}
	}
	return h.Trust.Caveat()
}

// Caveat is the one line a renderer shows beside an excerpt, or "" when the hit
// carries no caution worth spending a line on.
//
// Deliberately silent for an ordinary transcription: a caveat on every row is a
// caveat on none, and the rows that need one stop standing out.
func (t *HitTrust) Caveat() string {
	if t == nil {
		return "how this was read was never recorded — not a claim that it is reliable"
	}
	switch {
	case t.DescribedPct == DescribedUnmeasured:
		return "how much of this a model described was never measured"
	case t.DescribedPct >= int(describedPageThreshold*100):
		return fmt.Sprintf("a model's DESCRIPTION of an image (%d%%), not a transcription — nobody wrote these words", t.DescribedPct)
	case t.DescribedPct > int(describedTraceFloor*100):
		return fmt.Sprintf("%d%% of this document is a model describing an image, not transcribing text", t.DescribedPct)
	}
	return ""
}

// IsDescription reports whether this hit is a DESCRIPTION of a document — its
// caption and summary — rather than text from the document itself. True for a
// machine's and for a person's alike: neither is the instrument, and neither can
// be quoted as if it were.
func (h Hit) IsDescription() bool { return h.Origin != "" && h.Origin != FragOriginFrontmatter }

// pathPredicate returns a bare SQL predicate + its arg constraining d.path to
// documents whose path STARTS WITH pathPrefix (a subtree scope), or ("", nil) for
// an empty prefix. instr(path, prefix)=1 is an exact prefix match with no LIKE
// wildcard/escaping surprises; pass a trailing "/" for a clean directory subtree.
func pathPredicate(pathPrefix string) (string, []any) {
	if pathPrefix == "" {
		return "", nil
	}
	return "instr(d.path, ?) = 1", []any{pathPrefix}
}

// searchLocal runs a BM25 query and returns up to limit fragments, best first,
// constrained to the documents filter f admits (before the limit). The query is tokenized
// and OR-combined for recall — BM25 still floats the strongest matches to the top,
// and the ambient/notify use case wants recall over precision. Returns no error on
// zero matches (empty slice).
func (s *Store) searchLocal(query string, f SearchFilter, limit int) ([]Hit, error) {
	match := ftsQuery(query)
	if match == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 10
	}
	pred, pargs, err := filterPredicate(f)
	if err != nil {
		return nil, err
	}
	if pred != "" {
		pred = " AND " + pred
	}
	args := append([]any{match}, pargs...)
	// No LIMIT here: gone documents must be omitted BEFORE the page is cut,
	// and a gone document is known only by stat'ing its source (prune.go),
	// which SQL cannot do. Fetch every match, drop the gone ones, then
	// truncate — a page present documents can fill returns limit hits.
	rows, err := s.db.Query(
		`SELECT f.id, d.path, d.title, f.page, f.ord, f.text, f.page_spans, f.origin, f.start_line, f.end_line, f.symbol, f.content_id, f.refs, `+fromFileSQL+`, bm25(fragments_fts) AS score
		 FROM fragments_fts
		 JOIN fragments f ON f.id = fragments_fts.rowid
		 JOIN documents d ON d.id = f.doc_id
		 WHERE fragments_fts MATCH ?`+pred+`
		 ORDER BY score`, args...)
	if err != nil {
		return nil, fmt.Errorf("raglit: search: %w", err)
	}
	defer rows.Close()
	var hits []Hit
	for rows.Next() {
		var h Hit
		var bm25 float64
		var spans, refsStr string
		if err := rows.Scan(&h.ID, &h.Path, &h.Title, &h.Page, &h.Ord, &h.Text, &spans, &h.Origin,
			&h.StartLine, &h.EndLine, &h.Symbol, &h.ContentID, &refsStr, &h.fromFile, &bm25); err != nil {
			return nil, err
		}
		h.Refs = parseQuestionRefs(refsStr)
		// A fragment can cross page boundaries; f.page is only where it started.
		// Resolve the page the match is actually on — see hitpage.go.
		h.Page = HitPage(h.Page, spans, h.Text, query)
		h.Score = -bm25 // flip so higher = better
		hits = append(hits, h)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// A document whose file is gone is prunable, not searchable (prune.go).
	// Omitted before the limit, so gone hits do not starve the page.
	hits = s.dropGone(hits)
	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits, s.markMatched(query, hits)
}

// VecSearch is VecSearchPath with no path constraint.
func (s *Store) VecSearch(ctx context.Context, query string, limit int) ([]Hit, error) {
	return s.VecSearchPath(ctx, query, "", limit)
}

// VecSearchPath embeds the query and ranks fragments by cosine similarity, best
// first, optionally constrained to a path subtree (pathPrefix). Brute-force: it
// scans every stored vector in scope (fine for a local corpus; see embed.go).
// Requires SetEmbedder. Score is cosine in [-1,1] (higher = better). Fragments
// without a vector (indexed before embeddings were enabled) are invisible.
func (s *Store) VecSearchPath(ctx context.Context, query, pathPrefix string, limit int) ([]Hit, error) {
	return s.VecSearchFiltered(ctx, query, SearchFilter{PathPrefix: pathPrefix}, limit)
}

// VecSearchFiltered is VecSearchPath constrained by a SearchFilter, applied in
// each layer's scan before the ranking and the limit.
func (s *Store) VecSearchFiltered(ctx context.Context, query string, f SearchFilter, limit int) ([]Hit, error) {
	emb := s.textEmbedder()
	if emb == nil {
		return nil, fmt.Errorf("raglit: VecSearch needs an embedder (SetEmbedder)")
	}
	if strings.TrimSpace(query) == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 10
	}
	qv, err := emb.EmbedQuery(s.withActivity(ctx), query)
	if err != nil {
		return nil, err
	}
	return s.vecSearchOverlay(qv, query, f, limit)
}

// vecSearchOverlay is the branch overlay for vectors, the same shape as
// SearchPath's: this layer's hits, then the parent's for documents this layer
// does not shadow. The query is embedded once, by the top layer, and handed
// down — every layer shares the registry's embedder.
func (s *Store) vecSearchOverlay(qv []float32, query string, f SearchFilter, limit int) ([]Hit, error) {
	hits, err := s.vecSearchLocal(qv, query, f, limit)
	if err != nil || s.parent == nil {
		return hits, err
	}
	s.touchAccess()
	shadow, err := s.shadowedPaths()
	if err != nil {
		return nil, err
	}
	hits, err = s.overlayHits(hits, f, shadow, func(pf SearchFilter) ([]Hit, error) {
		return s.parent.vecSearchOverlay(qv, query, pf, limit)
	})
	if err != nil {
		return nil, err
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits, nil
}

// vecSearchLocal ranks this layer's own vectors only.
func (s *Store) vecSearchLocal(qv []float32, query string, f SearchFilter, limit int) ([]Hit, error) {
	pred, pargs, err := filterPredicate(f)
	if err != nil {
		return nil, err
	}
	where := ""
	if pred != "" {
		where = " WHERE " + pred
	}
	rows, err := s.db.Query(
		`SELECT f.id, d.path, d.title, f.page, f.ord, f.text, f.page_spans, f.origin, f.start_line, f.end_line, f.symbol, f.content_id, f.refs, `+fromFileSQL+`, fv.vec
		 FROM fragment_vectors fv
		 JOIN fragments f ON f.id = fv.fragment_id
		 JOIN documents d ON d.id = f.doc_id`+where, pargs...)
	if err != nil {
		return nil, fmt.Errorf("raglit: vecsearch: %w", err)
	}
	defer rows.Close()
	var hits []Hit
	for rows.Next() {
		var h Hit
		var blob []byte
		var spans, refsStr string
		if err := rows.Scan(&h.ID, &h.Path, &h.Title, &h.Page, &h.Ord, &h.Text, &spans, &h.Origin,
			&h.StartLine, &h.EndLine, &h.Symbol, &h.ContentID, &refsStr, &h.fromFile, &blob); err != nil {
			return nil, err
		}
		h.Refs = parseQuestionRefs(refsStr)
		// A vector hit has no literal terms to locate, so this usually falls back
		// to the fragment's start page. It is wired anyway: a semantic query whose
		// words DO appear gets the right page, and the two search paths must not
		// cite the same fragment differently.
		h.Page = HitPage(h.Page, spans, h.Text, query)
		h.Score = float64(dot(qv, decodeVec(blob)))
		hits = append(hits, h)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
	// Best first until limit, skipping documents whose file is gone (prune.go).
	// After the sort, so only the hits returned are stat'ed, not every vector.
	kept := hits[:0]
	for _, h := range hits {
		if len(kept) == limit {
			break
		}
		if !s.gone(h) {
			kept = append(kept, h)
		}
	}
	hits = kept
	for i := range hits {
		sim := hits[i].Score
		hits[i].Similarity = &sim
	}
	return hits, s.markMatched(query, hits)
}

// HybridSearch is HybridSearchPath with no path constraint.
func (s *Store) HybridSearch(ctx context.Context, query string, limit int) ([]Hit, error) {
	return s.HybridSearchPath(ctx, query, "", limit)
}

// HybridSearchPath fuses BM25 and vector rankings with Reciprocal Rank Fusion
// (RRF) — the standard, score-scale-agnostic combiner: a fragment's fused score
// is the sum over each ranked list of 1/(rrfK + rank). It over-fetches from
// each side, so a fragment strong on either signal surfaces. Both sides honor the
// optional path subtree scope. Requires an embedder. Returns up to limit
// fragments, best fused first.
func (s *Store) HybridSearchPath(ctx context.Context, query, pathPrefix string, limit int) ([]Hit, error) {
	return s.HybridSearchFiltered(ctx, query, SearchFilter{PathPrefix: pathPrefix}, limit)
}

// HybridSearchFiltered is HybridSearchPath constrained by a SearchFilter. Both
// sides filter before they rank, so the fusion only ever sees qualifying
// fragments; RRF itself is unchanged.
func (s *Store) HybridSearchFiltered(ctx context.Context, query string, f SearchFilter, limit int) ([]Hit, error) {
	if s.textEmbedder() == nil {
		return nil, fmt.Errorf("raglit: HybridSearch needs an embedder (SetEmbedder)")
	}
	if limit <= 0 {
		limit = 10
	}
	pool := limit * 4
	lex, err := s.SearchFiltered(query, f, pool)
	if err != nil {
		return nil, err
	}
	vec, err := s.VecSearchFiltered(ctx, query, f, pool)
	if err != nil {
		return nil, err
	}
	return fuseRRF(lex, vec, limit), nil
}

// fuseRRF is Reciprocal Rank Fusion of a lexical and a vector ranking.
func fuseRRF(lex, vec []Hit, limit int) []Hit {
	const rrfK = 60.0
	// Keyed by document AND fragment id: on a branch the lists hold rows from
	// several layers, each its own database, and fragment ids collide across
	// them. A document comes from exactly one layer (shadowing), so the pair is
	// unique.
	type key struct {
		path string
		id   int64
	}
	fused := map[key]*Hit{}
	score := map[key]float64{}
	add := func(list []Hit) {
		for rank, h := range list {
			k := key{h.Path, h.ID}
			if f, ok := fused[k]; !ok {
				hc := h
				fused[k] = &hc
			} else if f.Similarity == nil {
				f.Similarity = h.Similarity
			}
			score[k] += 1.0 / (rrfK + float64(rank))
		}
	}
	add(lex)
	add(vec)

	// Fuse per DOCUMENT as well. The two rankings often reach the same document
	// through different fragments (a term in one, the meaning in another), and
	// per-fragment fusion never combines them, so a document only one ranking
	// found outranked one both found. Each document scores by its best rank in
	// each list; its highest-scoring fragment carries that score, and its other
	// fragments keep their own, which is never higher. Measured on GitLab's
	// history (bench/retrieval): MRR 0.587 -> 0.611 at a 2,000-character window.
	docScore := map[string]float64{}
	for _, list := range [][]Hit{lex, vec} {
		best := map[string]bool{}
		for rank, h := range list {
			if !best[h.Path] {
				best[h.Path] = true
				docScore[h.Path] += 1.0 / (rrfK + float64(rank))
			}
		}
	}
	lead := map[string]key{}
	for k := range fused {
		if l, ok := lead[k.path]; !ok || score[k] > score[l] || (score[k] == score[l] && k.id < l.id) {
			lead[k.path] = k
		}
	}

	out := make([]Hit, 0, len(fused))
	for k, h := range fused {
		h.Score = score[k]
		if lead[k.path] == k {
			h.Score = docScore[k.path]
		}
		out = append(out, *h)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		return out[i].ID < out[j].ID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// ftsQuery turns arbitrary user text into a safe FTS5 MATCH expression: each
// whitespace token is double-quoted (FTS5 string literal — internal quotes
// doubled), OR-joined. Quoting neutralizes FTS5 operators/punctuation in user
// input ("what's", "a-b", "OR") that would otherwise be a syntax error.
func ftsQuery(q string) string {
	var quoted []string
	for _, tok := range strings.Fields(q) {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		quoted = append(quoted, `"`+strings.ReplaceAll(tok, `"`, `""`)+`"`)
	}
	return strings.Join(quoted, " OR ")
}

// writeTx runs fn in a BEGIN IMMEDIATE transaction on one pooled connection.
// For a transaction whose reads decide its writes: IMMEDIATE takes the write
// lock before the first read, so it waits under busy_timeout like any writer,
// where a deferred BEGIN would read a snapshot and then fail to upgrade it
// with SQLITE_BUSY the moment another writer had committed.
func (s *Store) writeTx(ctx context.Context, fn func(*sql.Conn) error) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return err
	}
	if err := fn(conn); err != nil {
		_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
		return err
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
		return err
	}
	return nil
}

// isReadableText reports whether an extracted fragment is text at all.
//
// Two failures produce the same symptom — bytes where a transcription should be:
// an image extractor handing back the image, and an OCR client returning a raw
// response body on an error path. Both are caught here rather than at each call
// site, because the point is that nothing downstream should have to guess.
//
// Deliberately permissive about CONTENT: a survey is mostly numbers, a plat is
// mostly punctuation, and a foreign-language exhibit is mostly non-ASCII. What is
// rejected is text that is not valid UTF-8, or that is mostly control bytes —
// neither of which any transcription of any document should be.
func isReadableText(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	var ctrl, total int
	for _, r := range s {
		total++
		if r == utf8.RuneError || (unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t') {
			ctrl++
		}
	}
	if total == 0 {
		return false
	}
	// A tenth is far past anything a real document produces and far below what a
	// binary blob does, so the threshold does not have to be argued over.
	return ctrl*10 < total
}
