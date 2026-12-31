package raglit

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

// The captioning queue: durable work, drained at the endpoint's real concurrency.
//
// Three facts shape this, and only the first is about raglit.
//
//   - Identity is one bounded model call per document, and a corpus is hundreds.
//     A sweep that lives inside a command dies with the terminal, and nothing
//     else can see what is left. Rows survive that, and survive the machine.
//   - The endpoint serves TWO requests at a time. Firing a document per
//     goroutine does not make the model faster; it makes every request queue
//     inside the server, where raglit cannot see it, cannot resume it, and is
//     competing with its own ingest pipeline for the same two slots.
//   - Everything around the call — claiming a row, reassembling the document's
//     text, writing the caption back — is database work measured in
//     milliseconds. Doing it on the goroutine holding a slot leaves the model
//     idle while sqlite works, which wastes the scarce half of the system to
//     save nothing.
//
// So: one loader, `Slots` callers, one committer. A slot is held for the model
// call and nothing else.

// IdentityJob is one queued captioning task.
type IdentityJob struct {
	ID    int64  `json:"id"`
	Path  string `json:"path"`
	State string `json:"state"` // pending|running|done|skipped|error
	Force bool   `json:"force,omitempty"`
	// Mode is WHICH ask this job is: IdentityAskFull, IdentityAskTags (leave the
	// caption alone — the backfill for a corpus captioned before tags existed)
	// or IdentityAskFields (fill out the schema of the type it resolved as).
	Mode       string `json:"mode,omitempty"`
	Error      string `json:"error,omitempty"`
	EnqueuedAt int64  `json:"enqueued_at,omitempty"`
	StartedAt  int64  `json:"started_at,omitempty"`
	FinishedAt int64  `json:"finished_at,omitempty"`
}

// IdentityQueueStatus is the queue in one line: how much is left, how much is
// running, how much finished, and how much failed.
type IdentityQueueStatus struct {
	Pending int `json:"pending"`
	Running int `json:"running"`
	Done    int `json:"done"`
	// Skipped is documents there was nothing to caption for — a scanned page with
	// forty characters on it, an empty attachment. Its own state rather than a
	// failure: nothing went wrong, nothing will go better next time, and counting
	// it as failed puts a permanent red number on a corpus that is fine. Kept out
	// of the re-queue for the same reason.
	Skipped int `json:"skipped"`
	Failed  int `json:"failed"`
}

// Empty reports whether there is nothing outstanding.
func (q IdentityQueueStatus) Empty() bool { return q.Pending == 0 && q.Running == 0 }

// EnqueueIdentity queues one document for captioning. Idempotent per path: an
// existing pending/running row is left alone (re-queueing a document already in
// flight buys a duplicate model call and nothing else), and a TERMINAL row —
// done, skipped or error — is reset to pending. Returns false when an in-flight
// job already covers it.
//
// Reviving a skipped row is deliberate and is the reason this takes a path at
// all: the bulk enqueue leaves skips alone (nothing to read is not work), but a
// document named explicitly, or a --force sweep, is somebody saying that has
// changed — which it does the moment a document is re-OCR'd.
func (s *Store) EnqueueIdentity(path string, force bool) (bool, error) {
	return s.enqueueIdentity(path, force, IdentityAskFull)
}

// EnqueueTags queues one document for the TAGS-ONLY ask. Same queue, same
// rows, same resumability — a backfill of hundreds is the same shape of work
// as a captioning sweep and has no business being a second mechanism.
func (s *Store) EnqueueTags(path string, force bool) (bool, error) {
	return s.enqueueIdentity(path, force, IdentityAskTags)
}

// EnqueueFields queues one document for the SCHEMA ask: fill out the fields of
// the document type it resolved as.
func (s *Store) EnqueueFields(path string, force bool) (bool, error) {
	return s.enqueueIdentity(path, force, IdentityAskFields)
}

// The three asks a queued job can be. One queue, because they are the same
// shape of work — a bounded model call per document, hundreds of them, drained
// at the endpoint's real concurrency.
const (
	IdentityAskFull   = "identity"
	IdentityAskTags   = "tags"
	IdentityAskFields = "fields"
)

func (s *Store) enqueueIdentity(path string, force bool, mode string) (bool, error) {
	if strings.TrimSpace(path) == "" {
		return false, fmt.Errorf("raglit: enqueue identity: empty path")
	}
	now := time.Now().UnixNano()
	res, err := s.db.Exec(
		`INSERT INTO identity_jobs(path, state, force, mode, enqueued_at) VALUES(?, 'pending', ?, ?, ?)
		 ON CONFLICT(path) DO UPDATE SET
		   state       = 'pending',
		   force       = excluded.force,
		   mode        = excluded.mode,
		   error       = '',
		   enqueued_at = excluded.enqueued_at,
		   started_at  = 0,
		   finished_at = 0,
		   owner_pid   = 0
		 WHERE identity_jobs.state IN ('done','skipped','error')`,
		path, boolInt(force), mode, now)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// enqueueIdentityTx is EnqueueIdentity inside a caller's transaction — used by
// commitDoc so a new transcript and the caption it owes are one atomic fact.
//
// force is set, because this is only reached when the text a caption was written
// from is not the text the document now has. Without it the worker would find an
// existing caption and decline, which is exactly the stale caption being
// replaced. A PERSON's caption is still refused downstream (IdentifyDocument),
// and commitDoc does not queue those at all.
//
// mode is set EXPLICITLY, and must be. The row is one per path, so this revives
// whatever the last job on that document was — and a document whose last job
// was an extraction would have been re-armed as an extraction, leaving the
// caption this exists to refresh untouched and nothing saying so.
func enqueueIdentityTx(ctx context.Context, tx dbExecer, path string) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO identity_jobs(path, state, force, mode, enqueued_at) VALUES(?, 'pending', 1, 'identity', ?)
		 ON CONFLICT(path) DO UPDATE SET
		   state='pending', force=1, mode='identity', error='', enqueued_at=excluded.enqueued_at,
		   started_at=0, finished_at=0, owner_pid=0
		 WHERE identity_jobs.state IN ('done','skipped','error')`,
		path, time.Now().UnixNano())
	return err
}

// EnqueueIdentityFor queues every given path, reporting how many rows it added
// or revived. Paths already in flight are skipped, not duplicated.
func (s *Store) EnqueueIdentityFor(paths []string, force bool) (int, error) {
	n := 0
	for _, p := range paths {
		queued, err := s.EnqueueIdentity(p, force)
		if err != nil {
			return n, err
		}
		if queued {
			n++
		}
	}
	return n, nil
}

// EnqueueMissingIdentities queues every document with no caption yet — or, with
// force, every document. Returns how many were queued.
func (s *Store) EnqueueMissingIdentities(force bool) (int, error) {
	if force {
		docs, derr := s.Documents()
		if derr != nil {
			return 0, derr
		}
		var paths []string
		for _, d := range docs {
			paths = append(paths, d.Path)
		}
		return s.EnqueueIdentityFor(paths, true)
	}
	missing, stale, err := s.captionableMissing()
	if err != nil {
		return 0, err
	}
	n, err := s.EnqueueIdentityFor(missing, false)
	if err != nil {
		return n, err
	}
	// A stale caption EXISTS, and a job without force keeps an existing caption
	// and closes done — which is how 220 copied-example captions sat through a
	// sweep that had found every one of them. A person's is still kept: the
	// precondition never overwrites one, force or not.
	m, err := s.EnqueueIdentityFor(stale, true)
	return n + m, err
}

// EnqueueStaleIdentityModel queues every captioned document whose identity
// artifacts were generated by a model other than the configured one, so the
// corpus converges on the configured model. A person's caption
// (gen_source='person') is never re-queued, and an empty model returns 0:
// with no configured model there is nothing to converge on. Forced, so the
// drain replaces an existing machine caption instead of keeping it.
func (s *Store) EnqueueStaleIdentityModel(model string) (int, error) {
	if strings.TrimSpace(model) == "" {
		return 0, nil
	}
	rows, err := s.db.Query(
		`SELECT path FROM documents
		  WHERE TRIM(gen_name) <> '' AND gen_source <> 'person' AND gen_model <> ?
		  ORDER BY added_at`, model)
	if err != nil {
		return 0, err
	}
	var paths []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			rows.Close()
			return 0, err
		}
		paths = append(paths, p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()
	return s.EnqueueIdentityFor(paths, true)
}

// EnqueueTagsFor queues every given path for the tags-only ask.
func (s *Store) EnqueueTagsFor(paths []string, force bool) (int, error) {
	n := 0
	for _, p := range paths {
		queued, err := s.EnqueueTags(p, force)
		if err != nil {
			return n, err
		}
		if queued {
			n++
		}
	}
	return n, nil
}

// EnqueueMissingTags queues every CAPTIONED document that has no tags — or,
// with force, every captioned document. The backfill for a corpus captioned
// before tags existed.
func (s *Store) EnqueueMissingTags(force bool) (int, error) {
	var paths []string
	if force {
		ids, err := s.Identities()
		if err != nil {
			return 0, err
		}
		for _, st := range ids {
			if !st.Empty() {
				paths = append(paths, st.Path)
			}
		}
	} else {
		var err error
		if paths, err = s.DocumentsMissingTags(); err != nil {
			return 0, err
		}
	}
	return s.EnqueueTagsFor(paths, force)
}

// EnqueueFieldsFor queues every given path for the schema ask.
func (s *Store) EnqueueFieldsFor(paths []string, force bool) (int, error) {
	n := 0
	for _, p := range paths {
		queued, err := s.EnqueueFields(p, force)
		if err != nil {
			return n, err
		}
		if queued {
			n++
		}
	}
	return n, nil
}

// EnqueueMissingFields queues every document that resolved as a registered type
// and has no extraction yet — or, with force, every document that resolved as
// one. A person's extraction is still refused downstream.
func (s *Store) EnqueueMissingFields(force bool) (int, error) {
	var paths []string
	if force {
		ids, err := s.Identities()
		if err != nil {
			return 0, err
		}
		for _, st := range ids {
			if strings.TrimSpace(st.DocType) != "" {
				paths = append(paths, st.Path)
			}
		}
	} else {
		var err error
		if paths, err = s.ExtractableMissing(); err != nil {
			return 0, err
		}
	}
	return s.EnqueueFieldsFor(paths, force)
}

// captionableMissing is every document that OWES a caption: missing, those
// that have none; stale, those whose caption was written from a transcript the
// document no longer has (gen_text_hash empty or stale) or copies a prompt
// example. A person's caption is never owed again.
//
// Documents a previous sweep established have nothing to caption are excluded —
// re-queueing those is a guaranteed no-op that would nonetheless read as
// outstanding work forever. --force still reaches them, because "nothing to
// read" stops being true the moment a document is re-OCR'd.
//
// The staleness test is done in Go rather than SQL because the hash is over the
// REASSEMBLED text — overlapping windows are de-overlapped, which sqlite cannot
// express — and it is the same comparison commitDoc makes.
func (s *Store) captionableMissing() (missing, stale []string, err error) {
	stale, err = s.staleCaptions()
	if err != nil {
		return nil, nil, err
	}
	rows, err := s.db.Query(
		`SELECT d.path FROM documents d
		  WHERE TRIM(d.gen_name) = ''
		    AND NOT EXISTS (SELECT 1 FROM identity_jobs j WHERE j.path = d.path AND j.state = 'skipped')
		  ORDER BY d.added_at`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, nil, err
		}
		missing = append(missing, p)
	}
	return missing, stale, rows.Err()
}

// staleCaptions lists documents whose caption describes a transcript the
// document no longer has — the backlog form of the edge commitDoc fires. A
// caption with no recorded source text (written before the hash existed) counts
// as stale: it is exactly as trustworthy as one that is.
func (s *Store) staleCaptions() ([]string, error) {
	rows, err := s.db.Query(
		`SELECT path, gen_text_hash, gen_name FROM documents
		  WHERE TRIM(gen_name) <> '' AND gen_source <> 'person' ORDER BY added_at`)
	if err != nil {
		return nil, err
	}
	type doc struct{ path, hash, name string }
	var docs []doc
	for rows.Next() {
		var d doc
		if err := rows.Scan(&d.path, &d.hash, &d.name); err != nil {
			rows.Close()
			return nil, err
		}
		docs = append(docs, d)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	ctx := context.Background()
	var out []string
	for _, d := range docs {
		h, err := s.documentTextHash(ctx, d.path)
		if err != nil {
			continue
		}
		if h == d.hash && !s.captionCopiesExample(ctx, d.path, d.name) {
			continue
		}
		out = append(out, d.path)
	}
	return out, nil
}

// captionCopiesExample is the backlog form of the check Identify makes: a
// machine caption written before that check existed whose name is the prompt's
// example (copiesNameExample). The text is read only for names that carry the
// example's parties, so the rest of the backlog pays nothing for it.
func (s *Store) captionCopiesExample(ctx context.Context, path, name string) bool {
	if !copiesNameExample(name, "") {
		return false
	}
	text, err := s.IdentityText(ctx, path)
	return err == nil && copiesNameExample(name, text)
}

// claimNextIdentityJob takes the oldest pending row and marks it running.
//
// ONE statement, not a transaction, and that is load-bearing. A deferred
// transaction that SELECTs and then UPDATEs takes a read snapshot first, and
// upgrading it to a write fails with SQLITE_BUSY *immediately* if any other
// writer committed in between — busy_timeout does not apply to a snapshot
// upgrade, because waiting cannot help: the snapshot is already stale. With two
// writers in this worker alone (this claim, and the committer storing captions)
// that raced within seconds on a live index. An UPDATE ... RETURNING is a single
// write statement: it waits its turn like any other writer, and cannot see a
// snapshot that has moved under it.
//
// Returns nil when the queue is empty.
func (s *Store) claimNextIdentityJob() (*IdentityJob, error) {
	if s.Paused() {
		return nil, nil
	}
	var j IdentityJob
	var force int
	now := time.Now().UnixNano()
	err := s.db.QueryRow(
		`UPDATE identity_jobs SET state='running', started_at=?, owner_pid=?
		  WHERE id = (SELECT id FROM identity_jobs WHERE state='pending' ORDER BY id LIMIT 1)
		 RETURNING id, path, force, mode, enqueued_at`,
		// The claiming process is stamped for the same reason ingest stamps it: a
		// 'running' row outlives the process that owned it, and without the pid a
		// fresh worker cannot tell its own live work from a dead worker's leftovers.
		now, os.Getpid()).
		Scan(&j.ID, &j.Path, &force, &j.Mode, &j.EnqueuedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if j.Mode == "" {
		j.Mode = IdentityAskFull
	}
	j.State, j.Force, j.StartedAt = "running", force != 0, now
	return &j, nil
}

// finishIdentityJob records a job's outcome: done, skipped (with the reason a
// caption was not possible), or error.
func (s *Store) finishIdentityJob(id int64, err error) error {
	state, msg := "done", ""
	var short *ErrIdentityTooShort
	switch {
	case err == nil:
	case errors.As(err, &short):
		state, msg = "skipped", err.Error()
	default:
		state, msg = "error", err.Error()
	}
	_, e := s.db.Exec(`UPDATE identity_jobs SET state=?, error=?, finished_at=? WHERE id=?`,
		state, msg, time.Now().UnixNano(), id)
	return e
}

// CancelIdentityJob removes a PENDING identity job from the queue. Only a
// pending row is removed — a running job is mid-flight (requeueIdentityJob
// brings one back on a stop, which is a different decision), and a terminal
// row is a fact, not work.
//
// The row is deleted, not marked, the way Store.CancelJob does it for ingest:
// a pending caption is owed by the document, not by the row — EnqueueIdentity
// is idempotent per path, so asking again makes a fresh row, and a dead 'canceled'
// state would be a fourth terminal value every reader of the queue has to learn
// to ignore.
func (s *Store) CancelIdentityJob(id int64) error {
	res, err := s.db.Exec(`DELETE FROM identity_jobs WHERE id = ? AND state = 'pending'`, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("raglit: identity job %d not cancelable (only pending jobs can be canceled)", id)
	}
	return nil
}

// requeueIdentityJob returns a claimed row to pending, unowned. For a job cut
// off by a stop: the work was not done and not refused, so the next drain does
// it. Only a 'running' row moves.
func (s *Store) requeueIdentityJob(id int64) error {
	_, err := s.db.Exec(`UPDATE identity_jobs SET state='pending', started_at=0, owner_pid=0
		  WHERE id = ? AND state='running'`, id)
	return err
}

// ReclaimIdentityJobs returns rows left 'running' by a process that is gone to
// pending, and reports how many.
//
// Requeued rather than failed, which is the opposite of what ingest does with
// its orphans — and the difference is the work. An ingest job may have been
// killed BY its document (an OOM on a huge scan), so retrying it on every start
// is a crash loop. A caption is one bounded request on text already in the
// index: if it died, the process died, and redoing it costs one call.
func (s *Store) ReclaimIdentityJobs() (int, error) {
	rows, err := s.db.Query(`SELECT id, owner_pid FROM identity_jobs WHERE state='running'`)
	if err != nil {
		return 0, err
	}
	type orphan struct{ id, pid int64 }
	var orphans []orphan
	self := int64(os.Getpid())
	for rows.Next() {
		var o orphan
		if err := rows.Scan(&o.id, &o.pid); err != nil {
			rows.Close()
			return 0, err
		}
		if o.pid == self || processAlive(o.pid) {
			continue
		}
		orphans = append(orphans, o)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()
	for _, o := range orphans {
		if _, err := s.db.Exec(
			`UPDATE identity_jobs SET state='pending', started_at=0, owner_pid=0 WHERE id=? AND state='running'`,
			o.id); err != nil {
			return 0, err
		}
	}
	return len(orphans), nil
}

// IdentityQueue reports the queue's counts.
func (s *Store) IdentityQueue() (IdentityQueueStatus, error) {
	var q IdentityQueueStatus
	rows, err := s.db.Query(`SELECT state, COUNT(*) FROM identity_jobs GROUP BY state`)
	if err != nil {
		return q, err
	}
	defer rows.Close()
	for rows.Next() {
		var state string
		var n int
		if err := rows.Scan(&state, &n); err != nil {
			return q, err
		}
		switch state {
		case "pending":
			q.Pending = n
		case "running":
			q.Running = n
		case "done":
			q.Done = n
		case "skipped":
			q.Skipped = n
		case "error":
			q.Failed = n
		}
	}
	return q, rows.Err()
}

// IdentityJobs lists the queue, newest first, optionally only one state.
func (s *Store) IdentityJobs(state string, limit int) ([]IdentityJob, error) {
	q := `SELECT id, path, state, force, mode, error, enqueued_at, started_at, finished_at FROM identity_jobs`
	var args []any
	if state != "" {
		q += ` WHERE state = ?`
		args = append(args, state)
	}
	q += ` ORDER BY id DESC`
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []IdentityJob
	for rows.Next() {
		var j IdentityJob
		var force int
		if err := rows.Scan(&j.ID, &j.Path, &j.State, &force, &j.Mode, &j.Error,
			&j.EnqueuedAt, &j.StartedAt, &j.FinishedAt); err != nil {
			return nil, err
		}
		j.Force = force != 0
		if j.Mode == "" {
			j.Mode = IdentityAskFull
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// DefaultIdentitySlots is how wide this worker's caption pipeline is.
//
// It used to be a CAPACITY CLAIM — "two, because that is what the endpoint
// serves concurrently" — and that was a number about a server written down in
// raglit, which is exactly the kind that goes stale when the model layout
// changes. It is no longer one: the identity model has its own admission channel
// (modelchan.go), learned from the server's own backpressure, and that is what
// bounds requests now.
//
// So this is just how many captions may be ASSEMBLED and in flight at once. Four
// rather than two, because the extra callers cost a goroutine each and simply
// wait in Acquire when the model is narrow — while a model that turns out to
// serve several would otherwise be held to two by a constant nobody revisited.
const DefaultIdentitySlots = 4

// IdentityWorker drains the captioning queue.
//
// Shaped as a pipeline rather than as N self-contained workers, because the
// model is the scarce resource and everything else is sqlite: a loader claims
// rows and reassembles document text, `Slots` callers do NOTHING but the model
// call, and a committer writes the captions and closes the rows. A slot is held
// for the request and not a millisecond longer.
type IdentityWorker struct {
	Store *Store
	// Slots is how many model calls are in flight. 0 → DefaultIdentitySlots.
	Slots int
	// IdlePoll is how long Run waits when the queue is empty. Default 2s.
	IdlePoll time.Duration
	// OnDone, when set, is called for each finished job — for a CLI that wants
	// to print progress. Called from the committer, one at a time.
	OnDone func(job IdentityJob, id DocIdentity, err error)
	// OnReclaim, when set, reports rows requeued from a dead process at the top
	// of a Drain. Worth saying out loud: those documents are about to be redone,
	// so a count that does not match what was asked for has an explanation.
	OnReclaim func(n int)
	// OnAbout, when set, is called after a Drain that ends cleanly, to report the
	// index About: stale is whether it was behind the corpus, wrote whether a
	// regeneration happened, and notice is set (not an error) when a
	// regeneration was owed and skipped — no identifier configured, or no
	// captioned document yet. Such outcomes are a line worth printing, not a
	// failed drain.
	OnAbout func(stale, wrote bool, notice string)
}

// identityTask is one job in flight between the pipeline's stages.
type identityTask struct {
	job  IdentityJob
	text string
	// textHash fingerprints the INDEXED text as it stood when this job was
	// loaded, so the caption records what it was written from and a later commit
	// can tell whether the transcript has moved. Computed by the loader, off a
	// slot, from the same read.
	textHash string
	// tagCtx is the index's established tag vocabulary as it stood when this job
	// was loaded (Store.TagContext). Read by the loader, off a slot, and carried
	// per task rather than held on the Identifier — one *Identifier is shared by
	// every slot and every index, so a field there would be a data race and
	// would leak one index's vocabulary into the next. Read per job rather than
	// once per drain so a corpus captioned from empty aligns with the terms it
	// has established so far.
	// ask is everything about the index that shapes the answer — the tag
	// vocabulary, the corpus owner's hint, the registered document types — read
	// by the loader, off a slot, and carried per task rather than held on the
	// Identifier: one *Identifier is shared by every slot and every index, so
	// state there is a data race and leaks one index's context into the next.
	//
	// Read per job rather than once per drain so a corpus captioned from empty
	// aligns with the vocabulary it has established so far.
	ask IdentityAsk
	// cur is the identity as it stood when the job was loaded. A tags-only job
	// writes tags INTO it, so the caption and its authorship survive untouched.
	cur DocIdentity
	// docType is the type definition a fields job extracts against, loaded with
	// everything else off the slot.
	docType DocType
	id      DocIdentity
	fields  DocFields
	err     error
}

// loadJobPrecondition decides whether this job may proceed, per ask. The three
// have DIFFERENT keep rules, and getting them the same way round is what makes
// one queue serve all three:
//
//   - identity declines a caption that already exists (and a person's always).
//   - tags REQUIRE a caption — it is the precondition, not the reason to
//     decline — and a person's is kept by not touching it rather than by
//     refusing the job. What they decline is a document that already has tags.
//   - fields require a resolved document type, and decline an extraction that
//     already exists (and a person's always).
func (w *IdentityWorker) loadJobPrecondition(t *identityTask, job IdentityJob, cur DocIdentity) error {
	switch job.Mode {
	case IdentityAskTags:
		if cur.Empty() {
			return fmt.Errorf("raglit: no caption to tag — run identify first")
		}
		if len(cur.ContentTags) > 0 && !job.Force {
			return ErrIdentityKept
		}
	case IdentityAskFields:
		if strings.TrimSpace(cur.DocType) == "" {
			return ErrNoDocType
		}
		dt, err := w.Store.DocTypeByName(cur.DocType)
		if err != nil {
			return err
		}
		t.docType = dt
		f, err := w.Store.DocumentFields(job.Path)
		if err != nil {
			return err
		}
		if f.ByPerson() {
			return ErrIdentityKept
		}
		// An extraction answering the type's CURRENT questions is done. One
		// written under an older schema, or from a transcript the document no
		// longer has, is work owed — declining it would leave a record that
		// looks right and answers questions nobody is asking.
		if !f.Empty() && !job.Force {
			why, serr := w.Store.fieldsStaleness(context.Background(), job.Path, f, dt)
			if serr != nil {
				return serr
			}
			if !why.Stale() {
				return ErrIdentityKept
			}
		}
	default:
		if cur.ByPerson() || (!cur.Empty() && !job.Force) {
			return ErrIdentityKept
		}
	}
	return nil
}

// Drain works the queue until it is empty, returning how many jobs finished
// (successfully or not). This is the whole sweep for a CLI; Run is the daemon's
// version, which waits for more work instead of returning.
func (w *IdentityWorker) Drain(ctx context.Context) (int, error) {
	// Orphans first. A row left 'running' by a process that is gone is work
	// nobody is doing and nothing retries: it is not pending, so no drain claims
	// it, and it is not terminal, so no report counts it as failed. It simply
	// sits, and the queue reads as busy forever.
	//
	// Reclaiming lived only in `serve.go`, so the CLI drains — `raglit identify`
	// and `raglit fields`, the paths a person actually types — never did it.
	// Measured on the FDA corpus: two interrupted sweeps left 6 documents stuck,
	// and a later full sweep reported "identified 66 document(s)" while those 6
	// stayed exactly where they were, uncaptioned and unmentioned.
	//
	// Here rather than at each call site for the same reason the withdrawal
	// filter moved into Problems(): whoever adds the next caller cannot forget
	// it. Rows owned by a LIVE pid, and by this process, are left alone.
	if w.Store != nil {
		if n, err := w.Store.ReclaimIdentityJobs(); err == nil && n > 0 && w.OnReclaim != nil {
			w.OnReclaim(n)
		}
	}
	// Until it is EMPTY, not until one pass ends. A finished caption can queue
	// the extraction it established (see the chaining in run), and the loader
	// for this pass has already seen an empty queue and stopped by then — so a
	// single pass would leave that extraction sitting pending and report the
	// drain complete.
	total := 0
	for {
		n, err := w.run(ctx, false)
		total += n
		if err != nil || n == 0 || ctx.Err() != nil {
			// A clean exit is n == 0 with no error and no cancelled ctx — the
			// loop's own stop condition with nothing in the other two. The hook
			// runs only then: an interrupted sweep leaves a corpus mid-write,
			// and that is not the corpus an About should be written from.
			if n == 0 && err == nil && ctx.Err() == nil {
				w.refreshAbout(ctx)
			}
			return total, err
		}
	}
}

// refreshAbout rewrites the index About when the corpus has moved past the
// digest threshold. It sits at the end of a clean Drain, not at each call
// site, for the same reason the orphan reclamation does: the CLI and the
// daemon both drain through here, and whoever adds the next caller cannot
// forget it. The sweep just finished, so a stale About now describes a corpus
// that no longer exists, and the rewrite is the same kind of model pass the
// sweep just paid, one level up.
//
// An About that is owed and cannot be written — no identifier configured, no
// captioned document yet, a failed model call — is a notice, reported to
// OnAbout, not a failure: the drain itself is done, and the About stays
// exactly as stale as it was, which the pane already says.
func (w *IdentityWorker) refreshAbout(ctx context.Context) {
	if w.Store == nil {
		return
	}
	d, err := w.Store.IndexDigest()
	if err != nil {
		if w.OnAbout != nil {
			w.OnAbout(false, false, "the index digest will not read: "+err.Error())
		}
		return
	}
	if !d.AboutStale {
		if w.OnAbout != nil {
			w.OnAbout(false, false, "")
		}
		return
	}
	_, werr := w.Store.WriteIndexAbout(ctx)
	switch {
	case werr == nil:
		if w.OnAbout != nil {
			w.OnAbout(true, true, fmt.Sprintf("regenerated the index About (written from %d documents, now %d)", d.AboutDocs, d.Documents))
		}
	case errors.Is(werr, ErrNoIdentifier):
		if w.OnAbout != nil {
			w.OnAbout(true, false, "the index About is stale, but no identifier is configured to rewrite it")
		}
	case errors.Is(werr, ErrAboutNotReady):
		if w.OnAbout != nil {
			w.OnAbout(true, false, "the index About is stale, but "+strings.TrimPrefix(ErrAboutNotReady.Error(), "raglit: "))
		}
	default:
		if w.OnAbout != nil {
			w.OnAbout(true, false, "the index About is stale and the rewrite failed: "+werr.Error())
		}
	}
}

// Run drains forever, sleeping IdlePoll between empty polls, until ctx is done.
func (w *IdentityWorker) Run(ctx context.Context) {
	_, _ = w.run(ctx, true)
}

func (w *IdentityWorker) run(ctx context.Context, forever bool) (int, error) {
	if w.Store == nil {
		return 0, fmt.Errorf("raglit: identity worker has no store")
	}
	idf := w.Store.identity()
	if idf == nil {
		return 0, ErrNoIdentifier
	}
	slots := w.Slots
	if slots <= 0 {
		slots = DefaultIdentitySlots
	}
	poll := w.IdlePoll
	if poll <= 0 {
		poll = 2 * time.Second
	}

	// Buffered by ONE. A claimed row reads as 'running' to everything else, so a
	// deep buffer would report work in flight that is sitting in memory — and on
	// a crash, that is what has to be reclaimed. One document prepared ahead is
	// enough that a slot never waits on sqlite for its next input.
	loaded := make(chan identityTask, 1)
	finished := make(chan identityTask, slots)

	var loadErr error
	// The loader is waited for before run returns, and what it left in loaded is
	// requeued. A slot stops on ctx without emptying loaded, so without this the
	// loader can outlive run, claim a row a stop just requeued, and leave it
	// 'running' after the drain is over.
	loaderDone := make(chan struct{})
	go func() {
		defer close(loaderDone)
		defer close(loaded)
		for ctx.Err() == nil {
			job, err := w.Store.claimNextIdentityJob()
			if err != nil {
				loadErr = err
				return
			}
			if job == nil {
				if !forever {
					return
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(poll):
				}
				continue
			}
			t := identityTask{job: *job}
			// Everything a caption needs, read here rather than on a slot: the
			// document's own words (origin='' — a re-run must read the document,
			// not the last caption of it) and whether this job may replace what
			// is already recorded.
			cur, err := w.Store.DocumentIdentity(job.Path)
			t.cur = cur
			if err == nil {
				err = w.loadJobPrecondition(&t, *job, cur)
			}
			switch {
			case err != nil:
				t.err = err
			default:
				// The reading in force, not the machine's first attempt at it:
				// a corrected page is what the document says. See IdentityText.
				text, derr := w.Store.IdentityText(ctx, job.Path)
				switch {
				case derr != nil:
					t.err = derr
				case contentChars(text) < identityMinTextChars:
					// Decided here rather than in the model call: it is a property
					// of the text, and a document with nothing in it should not
					// occupy a slot to be told so.
					t.err = &ErrIdentityTooShort{Chars: contentChars(text)}
				default:
					t.text = text
					if ask, aerr := w.Store.identityAsk(job.Path, text); aerr == nil {
						t.ask = ask
					} else {
						t.err = aerr
					}
					if h, herr := w.Store.documentTextHash(ctx, job.Path); herr == nil {
						t.textHash = h
					}
				}
			}
			select {
			case loaded <- t:
			case <-ctx.Done():
				// Claimed and never handed on: back to pending, or it stays
				// 'running' under this pid, which nothing reclaims.
				_ = w.Store.requeueIdentityJob(t.job.ID)
				return
			}
		}
	}()

	var wg sync.WaitGroup
	for i := 0; i < slots; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for t := range loaded {
				if t.err == nil {
					switch t.job.Mode {
					case IdentityAskTags:
						t.id = t.cur
						t.id.ContentTags, t.id.RoleTags, t.err =
							idf.IdentifyTags(ctx, t.ask)
					case IdentityAskFields:
						t.fields, t.err = idf.ExtractFields(
							ctx, t.text, t.docType, t.ask.IndexHint)
					default:
						t.id, t.err = idf.Identify(ctx, t.ask)
					}
					t.text = ""     // done with it; do not carry a document through the queue
					t.ask.Text = "" // same
				}
				select {
				case finished <- t:
				case <-ctx.Done():
					_ = w.Store.requeueIdentityJob(t.job.ID) // same as the loader
					return
				}
			}
		}()
	}
	go func() { wg.Wait(); close(finished) }()

	n := 0
	var firstErr error
	for t := range finished {
		// The write, off the slot. A caption that fails to store is a failed
		// job, not a lost one — the row keeps the reason.
		err := t.err
		if err == nil {
			switch t.job.Mode {
			case IdentityAskFields:
				t.fields.TextHash = t.textHash
				t.fields.TypeHash = t.docType.Hash()
				err = w.Store.SetDocumentFields(ctx, t.job.Path, t.fields)
			case IdentityAskTags:
				// A tags-only job keeps the hash the CAPTION was written from. The
				// caption is what goes stale when the transcript moves, and stamping
				// it with text no caption was read from would claim it is current
				// and silence the re-arm in commitDoc.
				err = w.Store.SetDocumentIdentity(ctx, t.job.Path, t.id)
			default:
				t.id.TextHash = t.textHash
				err = w.Store.SetDocumentIdentity(ctx, t.job.Path, t.id)
			}
		}
		if err != nil && ctx.Err() != nil && errors.Is(err, context.Canceled) {
			// Cut off by a stop (in the model call or the write), not failed by
			// the document. Runner.Done waits for this drain, so without this
			// every stop or reload during a caption would leave a failed row that
			// nothing retries. Back to pending, as a cancelled ingest job is
			// (worker.go).
			if ferr := w.Store.requeueIdentityJob(t.job.ID); ferr != nil && firstErr == nil {
				firstErr = ferr
			}
			continue
		}
		if errors.Is(err, ErrIdentityKept) {
			// Not a failure: something already answers for this document. The row
			// closes done, so a re-run does not keep re-asking.
			err = nil
		}
		// A too-short document closes SKIPPED, carrying the reason — see
		// finishIdentityJob. It is passed through here rather than nil'd so the
		// row records why, and so a caller's OnDone can tell the two apart.
		if ferr := w.Store.finishIdentityJob(t.job.ID, err); ferr != nil && firstErr == nil {
			firstErr = ferr
		}
		// A caption can establish a document type, and the extraction that owes
		// must run AFTER it — not beside it. The rows are one per path, so this
		// is the chaining point rather than a second queue: the identity job has
		// just closed terminal, which is exactly the state EnqueueFields can
		// revive. Queued here rather than left to the next sweep so a fresh
		// ingest lands captioned AND extracted without a person asking twice.
		if err == nil && t.job.Mode == IdentityAskFull {
			if owes, oerr := w.Store.owesFields(ctx, t.job.Path); oerr == nil && owes {
				if _, qerr := w.Store.EnqueueFields(t.job.Path, false); qerr != nil && firstErr == nil {
					firstErr = qerr
				}
			}
		}
		if w.OnDone != nil {
			w.OnDone(t.job, t.id, err)
		}
		n++
	}
	<-loaderDone
	// A task the loader buffered as the slots stopped was claimed and never run.
	for t := range loaded {
		_ = w.Store.requeueIdentityJob(t.job.ID)
	}
	if loadErr != nil && firstErr == nil {
		firstErr = loadErr
	}
	return n, firstErr
}
