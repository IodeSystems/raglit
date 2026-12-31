package raglit

import (
	"context"
	"database/sql"
	"fmt"
)

// Recording every version of what a page says.
//
// Raw SQL rather than the generated layer, matching the precedent set for FTS5
// and the vector scan: this table was added after the queries were generated and
// the four statements here are simpler than a regeneration cycle.

// PageReading is one version of a page's text.
type PageReading struct {
	Doc    string `json:"doc"`
	Page   int    `json:"page"`
	Seq    int    `json:"seq"`
	Text   string `json:"text"`
	Source string `json:"source"` // machine | corrected
	// Engine and Model say WHICH reader produced this, where Source says only
	// whether it was a machine at all. A corpus read by a text layer, then
	// tesseract, then one vision model, then another cannot answer "how far do I
	// trust this page" while all four are equally "machine".
	Engine string `json:"engine,omitempty"` // vision | tesseract | paddleocr | text-layer
	Model  string `json:"model,omitempty"`  // the model id behind the engine, when it has one
	// Strategy is the name of the ocr_strategy the read was made under
	// (indexes.<name>.ocr_strategy, else the project default). Empty when no
	// strategy is named, and for readings recorded before the column existed.
	Strategy string `json:"strategy,omitempty"`
	Note     string `json:"note,omitempty"`
	By       string `json:"by,omitempty"`
	At       string `json:"at,omitempty"`
	Active   bool   `json:"active"`
}

// AddPageReading appends a reading and makes it the active one.
//
// Appends rather than replaces. The previous reading stays, marked inactive, so
// "what did this page say before somebody checked it" remains answerable — which
// is the whole reason a correction is an attestation rather than an edit.
func (s *Store) AddPageReading(ctx context.Context, r PageReading) error {
	if r.Doc == "" || r.Page < 1 {
		return fmt.Errorf("raglit: a page reading needs a document and a page")
	}
	// BEGIN IMMEDIATE: the reads below decide the write, so they must see the
	// queue the write lands in. A deferred transaction would read first and
	// fail to upgrade with SQLITE_BUSY if the worker pool committed meanwhile —
	// and the ingest callers drop this error, so the page reading would be
	// lost without a word. Taking the write lock up front waits under
	// busy_timeout instead.
	active := 1
	if err := s.writeTx(ctx, func(tx *sql.Conn) error {
		return addPageReadingTx(ctx, tx, r, &active)
	}); err != nil {
		return err
	}
	// A correction changes what the document SAYS, so the caption written from
	// the old reading is owed again — the same edge a re-read fires, from the
	// other direction. The document's own caption is left alone when a person
	// wrote it; IdentifyDocument refuses those anyway, and queueing work that is
	// certain to be declined is just noise in the queue.
	if active == 1 && r.Source == "corrected" && s.identity() != nil {
		if cur, err := s.DocumentIdentity(r.Doc); err == nil && !cur.ByPerson() && !cur.Empty() {
			_, _ = s.EnqueueIdentity(r.Doc, true)
		}
	}
	return nil
}

// addPageReadingTx is AddPageReading's transaction body. It sets *active to 0
// when the reading lands inactive or is not stored (identical text).
func addPageReadingTx(ctx context.Context, tx *sql.Conn, r PageReading, active *int) error {
	var next sql.NullInt64
	if err := tx.QueryRowContext(ctx,
		`SELECT MAX(seq) FROM page_readings WHERE doc = ? AND page = ?`, r.Doc, r.Page).Scan(&next); err != nil {
		return err
	}
	seq := int(next.Int64) + 1

	// Identical text is not a new version. Re-ingesting a document nobody
	// corrected would otherwise grow a row per read forever.
	var same int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM page_readings WHERE doc = ? AND page = ? AND seq = ? AND text = ?`,
		r.Doc, r.Page, seq-1, r.Text).Scan(&same); err != nil {
		return err
	}
	if same > 0 {
		*active = 0
		return nil
	}

	// A machine NEVER unseats a person.
	//
	// Re-reading is routine — a new engine, a better model, a --fresh ingest —
	// and every one of those arrives claiming to be the latest word on the page.
	// If the newest reading always won, the first re-OCR after a correction would
	// silently put the machine's text back in force, and the correction would
	// survive only as history. So a machine reading lands INACTIVE when a person's
	// correction holds the page: recorded in full, available to compare, not in
	// force. A person's reading always takes the seat.
	if r.Source != "corrected" {
		var heldByPerson int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM page_readings WHERE doc = ? AND page = ? AND active = 1 AND source = 'corrected'`,
			r.Doc, r.Page).Scan(&heldByPerson); err != nil {
			return err
		}
		if heldByPerson > 0 {
			*active = 0
		}
	}
	if *active == 1 {
		if _, err := tx.ExecContext(ctx,
			`UPDATE page_readings SET active = 0 WHERE doc = ? AND page = ?`, r.Doc, r.Page); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO page_readings(doc, page, seq, text, source, engine, model, strategy, note, read_by, read_at, active)
		 VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
		r.Doc, r.Page, seq, r.Text, r.Source, r.Engine, r.Model, r.Strategy, r.Note, r.By, r.At, *active)
	return err
}

// PageReadings returns every recorded version of one page, oldest first.
func (s *Store) PageReadings(ctx context.Context, doc string, page int) ([]PageReading, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT doc, page, seq, text, source, engine, model, strategy, note, read_by, read_at, active
		   FROM page_readings WHERE doc = ? AND page = ? ORDER BY seq`, doc, page)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PageReading
	for rows.Next() {
		var r PageReading
		var active int
		if err := rows.Scan(&r.Doc, &r.Page, &r.Seq, &r.Text, &r.Source, &r.Engine, &r.Model, &r.Strategy, &r.Note, &r.By, &r.At, &active); err != nil {
			return nil, err
		}
		r.Active = active == 1
		out = append(out, r)
	}
	return out, rows.Err()
}

// SupersededPages lists documents holding a page whose reading was replaced —
// the corpus's record of where a machine read was found wanting.
func (s *Store) SupersededPages(ctx context.Context) ([]PageReading, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT doc, page, seq, text, source, engine, model, strategy, note, read_by, read_at, active
		   FROM page_readings WHERE active = 0 ORDER BY doc, page, seq`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PageReading
	for rows.Next() {
		var r PageReading
		var active int
		if err := rows.Scan(&r.Doc, &r.Page, &r.Seq, &r.Text, &r.Source, &r.Engine, &r.Model, &r.Strategy, &r.Note, &r.By, &r.At, &active); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// RecordReadingsInto wires a judgement store to an index so that every change to
// a page's ACTIVE reading lands as a row.
//
// This is the hook the interface exposes, used for its intended purpose: a
// correction invalidates things it does not own — the export beside the document
// and the fragments in the index — and neither notices on its own. Registering
// here means a person correcting a page leaves a visible, queryable version
// history rather than a silently changed file.
func RecordReadingsInto(js Judgements, s *Store) {
	js.OnTranscriptionChange(func(c TranscriptionChange) {
		ctx := context.Background()
		// The reading being replaced is recorded first when it is not already
		// there, so the row history starts at what the machine said rather than
		// at the first time somebody disagreed with it.
		if c.Superseded != "" {
			if prev, err := s.PageReadings(ctx, c.Doc, c.Page); err == nil && len(prev) == 0 {
				_ = s.AddPageReading(ctx, PageReading{
					Doc: c.Doc, Page: c.Page, Text: c.Superseded, Source: "machine",
					Engine: s.engineForPage(c.Doc, c.Page),
				})
			}
		}
		_ = s.AddPageReading(ctx, PageReading{
			Doc: c.Doc, Page: c.Page, Text: c.Active.Text, Source: "corrected",
			Note: c.Active.Note, By: c.Active.By, At: c.Active.At,
		})
	})
}

// reconcileRetainedReadingsTx gates person-made readings retained by
// DeleteDocument (branch.go) on the content_hash a re-ingest just recorded.
//
// Only readings stamped at removal (content_hash != ”) are gated: a reading
// recorded for a live document was never retained, and its hash is not the
// removal-time hash. A stamped reading whose hash differs from the new one
// describes bytes the document no longer is, so it loses the active seat —
// the row stays as history, inactive, and a machine reading may now take the
// page. A stamped reading whose hash matches is the same content, so the
// newest such reading per page takes the active seat again; any other active
// reading on that page yields, preserving exactly one active reading per
// page. A newer unstamped person-made reading on the page is not unseated:
// it was made after removal, against the document as it now stands.
//
// An empty new hash carries no evidence of a change, so it gates nothing.
func reconcileRetainedReadingsTx(ctx context.Context, tx *sql.Conn, path, hash string) error {
	if hash == "" {
		return nil
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE page_readings SET active = 0
		   WHERE doc = ? AND source != 'machine' AND content_hash != '' AND content_hash != ? AND active = 1`,
		path, hash); err != nil {
		return err
	}
	// Same hash: clear every active reading on a page whose newest matching
	// retained reading is about to be seated, then seat only that reading.
	// Clearing page-wide — not just stamped rows — matters because a machine
	// re-read recorded between removal and SetDocumentHash may hold the
	// seat: AddPageReading only protects 'corrected' readings from a
	// machine, so a retained 'person' reading is unseated by it and the
	// reseat below would otherwise leave both active. Pages blocked by a
	// newer unstamped person-made reading are excluded here exactly as in
	// the reseat below, so that reading keeps its seat.
	if _, err := tx.ExecContext(ctx,
		`UPDATE page_readings SET active = 0
		   WHERE doc = ? AND active = 1
		     AND EXISTS (SELECT 1 FROM page_readings p
		                 WHERE p.doc = page_readings.doc AND p.page = page_readings.page
		                   AND p.source != 'machine' AND p.content_hash = ?
		                   AND p.seq = (SELECT MAX(seq) FROM page_readings p2
		                                WHERE p2.doc = p.doc AND p2.page = p.page
		                                  AND p2.source != 'machine' AND p2.content_hash = ?)
		                   AND NOT EXISTS (SELECT 1 FROM page_readings p3
		                                   WHERE p3.doc = p.doc AND p3.page = p.page
		                                     AND p3.source != 'machine' AND p3.content_hash = ''
		                                     AND p3.seq > p.seq))`, path, hash, hash); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE page_readings SET active = 1
		   WHERE doc = ? AND source != 'machine' AND content_hash = ?
		     AND seq = (SELECT MAX(seq) FROM page_readings p2
		                 WHERE p2.doc = page_readings.doc AND p2.page = page_readings.page
		                   AND p2.source != 'machine' AND p2.content_hash = ?)
		     AND NOT EXISTS (SELECT 1 FROM page_readings p3
		                      WHERE p3.doc = page_readings.doc AND p3.page = page_readings.page
		                        AND p3.source != 'machine' AND p3.content_hash = ''
		                        AND p3.seq > page_readings.seq)`, path, hash, hash); err != nil {
		return err
	}
	return nil
}

// DocReadingHistory returns every recorded reading of every page of one
// document, in page then arrival order.
//
// Every version, not the active one. The whole reason readings accumulate as
// rows is that a correction must not erase what it replaced: the superseded text
// is what the index held when the document was cited, it is what a stale
// quotation elsewhere still matches, and "the OCR read 2015031104 for
// 201503110045" is itself evidence of how far a sheet can be trusted. A history
// that shows only the current answer throws away the thing the table exists for.
func (s *Store) DocReadingHistory(doc string) ([]PageReading, error) {
	rows, err := s.db.Query(`SELECT doc, page, seq, text, source, engine, model, strategy, note, read_by, read_at, active
		FROM page_readings WHERE doc = ? ORDER BY page, seq`, doc)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []PageReading
	for rows.Next() {
		var r PageReading
		var active int
		if err := rows.Scan(&r.Doc, &r.Page, &r.Seq, &r.Text, &r.Source, &r.Engine, &r.Model, &r.Strategy, &r.Note, &r.By, &r.At, &active); err != nil {
			return nil, err
		}
		r.Active = active != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// ActiveReadings returns the reading IN FORCE for each page of a document, by
// page number. Pages nobody has ruled on are absent — a document with no
// corrections returns an empty map, which is the common case and costs one
// indexed lookup.
func (s *Store) ActiveReadings(ctx context.Context, doc string) (map[int]PageReading, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT page, seq, text, source, engine, model, strategy, note, read_by, read_at
		   FROM page_readings WHERE doc = ? AND active = 1`, doc)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int]PageReading{}
	for rows.Next() {
		r := PageReading{Doc: doc, Active: true}
		if err := rows.Scan(&r.Page, &r.Seq, &r.Text, &r.Source, &r.Engine, &r.Model, &r.Strategy, &r.Note, &r.By, &r.At); err != nil {
			return nil, err
		}
		out[r.Page] = r
	}
	return out, rows.Err()
}

// engineForPage names the reader that produced a document's page, from the
// provenance ingest recorded. Empty when the page predates that record — which
// is the honest answer, not a guess.
func (s *Store) engineForPage(doc string, page int) string {
	var engine string
	err := s.db.QueryRow(
		`SELECT o.engine FROM ocr_pages o JOIN documents d ON d.id = o.doc_id
		  WHERE d.path = ? AND o.page = ?`, doc, page).Scan(&engine)
	if err != nil {
		return ""
	}
	return engine
}
