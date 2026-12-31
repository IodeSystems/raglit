-- Canonical raglit index schema. Source of truth for sqlc codegen AND the
-- runtime (store.go applies this same file via //go:embed). FTS5 search and the
-- vector cosine scan are NOT expressed as sqlc queries (sqlc's SQLite parser
-- can't model fts5 virtual tables / MATCH / bm25); those stay as raw SQL.
CREATE TABLE IF NOT EXISTS documents (
  id           INTEGER PRIMARY KEY,
  path         TEXT NOT NULL UNIQUE,
  title        TEXT NOT NULL DEFAULT '',
  added_at     INTEGER NOT NULL,
  content_hash TEXT NOT NULL DEFAULT '',  -- sha256 of the source bytes; skip re-ingest when unchanged
  -- How this DOCUMENT was fragmented (a document property, not a job's): 'text-overlap'
  -- (deterministic overlapping windows) or 'llm-seg' (a VLM already transcribed a
  -- page, so the model segments too). frag_recipe hashes ONLY the fragmentation
  -- inputs (mode + window/stride/floor + figure-prompt version), so a stride change
  -- marks exactly the affected documents stale — narrower than the pool recipe.
  frag_mode    TEXT NOT NULL DEFAULT '',
  frag_recipe  TEXT NOT NULL DEFAULT '',
  -- What this document IS, as opposed to what its file is called: a caption, a
  -- few sentences of what it covers, and a kind from a closed vocabulary. See
  -- identity.go. The path and title are NOT touched by any of this — a filename
  -- is what everything joins on, and "this file is called X and is actually Y"
  -- is itself a finding, so both are kept and both are shown.
  --
  -- gen_source records WHO said it: 'machine' (a model read the transcript) or
  -- 'person' (someone corrected it). A person's caption is not regenerated.
  gen_name     TEXT NOT NULL DEFAULT '',
  gen_summary  TEXT NOT NULL DEFAULT '',
  gen_kind     TEXT NOT NULL DEFAULT '',
  gen_source   TEXT NOT NULL DEFAULT '',
  gen_model    TEXT NOT NULL DEFAULT '',
  gen_at       INTEGER NOT NULL DEFAULT 0,
  -- The TEXT the caption was written from, hashed.
  --
  -- A caption is downstream of the transcript, so it goes stale when the
  -- transcript changes — and a re-read changes it constantly: a page that was a
  -- signature stamp becomes a purchase and sale agreement, a corrected reading
  -- replaces a misread certificate number. Without this the only detectable
  -- state was "has no caption at all", so a document whose text had been
  -- replaced wholesale kept a summary describing the old one, and nothing could
  -- tell the two apart.
  --
  -- Empty means unknown — a caption written before this column existed. Treated
  -- as stale, because it is exactly as trustworthy as an unverified one.
  gen_text_hash TEXT NOT NULL DEFAULT '',
  -- What the document is ABOUT, and what job it does in the corpus. Comma-
  -- separated because a tag is a short noun phrase with no comma in it (the
  -- validator enforces that) and a join table buys nothing at 3–5 tags per
  -- document that a LIKE and a count cannot already do.
  --
  -- gen_content_tags is an OPEN vocabulary and therefore drifts: "lead paint",
  -- "LBP" and "paint inspection" arrive from three documents meaning one thing.
  -- Two things hold it together — the identity prompt is seeded with the index's
  -- established tags (Store.TagContext), and `raglit audit-tags` reports the
  -- drift that got through so a person can merge it.
  --
  -- gen_role_tags is CLOSED (identityRoleKinds), for the same reason gen_kind is.
  gen_content_tags TEXT NOT NULL DEFAULT '',
  gen_role_tags    TEXT NOT NULL DEFAULT '',
  -- Which of the index's registered document types this document resolved as,
  -- empty for none (see doc_types). Chosen in the identity call rather than by
  -- a classifier of its own: the model is already reading the document to say
  -- what it is, and "which of these types is it" is that same question with a
  -- shorter list of answers.
  gen_doc_type TEXT NOT NULL DEFAULT '',
  -- The CALLER's tags (Store.SetTags), comma-separated like gen_content_tags.
  -- A column of its own because the identity model rewrites gen_content_tags on
  -- every caption: a caller's tag there would last until the next one. Nothing
  -- in raglit writes this but SetTags; a search filter reads it with the other
  -- two. Not text and not a fragment, so a tag is never a search hit.
  tags TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS fragments (
  id     INTEGER PRIMARY KEY,
  doc_id INTEGER NOT NULL REFERENCES documents(id) ON DELETE CASCADE,
  page   INTEGER NOT NULL DEFAULT 0,
  ord    INTEGER NOT NULL DEFAULT 0,
  text   TEXT NOT NULL,
  -- Half-open [start_off, end_off) byte span into the document's source text.
  -- Set on the text-overlap path (overlapping windows share text, so reassembly
  -- and same-doc dedup need exact spans); 0/0 on llm-seg, where a fragment is
  -- model-emitted text and not a span of anything.
  start_off INTEGER NOT NULL DEFAULT 0,
  end_off   INTEGER NOT NULL DEFAULT 0,
  -- Half-open [start_line, end_line) 1-based line span into the source text, so
  -- a hit can cite path:line. 0/0 is unknown: llm-seg, a paged document, or a
  -- fragment written before the columns existed. Set from the offsets on the
  -- text-overlap path for a pageless text document, or by the caller of
  -- Store.Ingest.
  start_line INTEGER NOT NULL DEFAULT 0,
  end_line   INTEGER NOT NULL DEFAULT 0,
  -- The dotted symbol path the fragment is ("Server.Start"), '' for none. Set by
  -- a code segmenter or the caller of Store.Ingest.
  symbol TEXT NOT NULL DEFAULT '',
  -- A stable id for this text: hex sha256 over (document path, symbol, text),
  -- with ":2", ":3"... on a repeat of the same three in one document
  -- (contentid.go). A re-ingest deletes and re-inserts every fragment, so the
  -- rowid changes; this does not while the text does not. Indexed in migrate(),
  -- not here: see the note there on indexes over migrated columns.
  content_id TEXT NOT NULL DEFAULT '',
  -- hex sha256 of `text`, the text the embedder is given (less the model's
  -- fixed DocPrefix). An ingest looks up a stored vector by it before embedding
  -- (reuse.go), so unchanged text costs no embed call. Set with content_id by
  -- setContentIDs; indexed in migrate(), like content_id.
  text_key TEXT NOT NULL DEFAULT '',
  -- Page boundaries WITHIN this fragment, as JSON [{"off":N,"page":P},...] where
  -- off is a byte offset into `text` at which page P's content begins.
  --
  -- A fragment spans pages: the assembler absorbs a continuation, or a sub-floor
  -- sibling, from the NEXT page into the open fragment and keeps only the start
  -- page in `page`. That made `page` right for a fragment's beginning and wrong
  -- for the rest of it, so a search hit inside one could not be resolved to the
  -- page it is actually on — which is the whole point of storing a page.
  -- Empty means the fragment lies entirely on `page`.
  page_spans TEXT NOT NULL DEFAULT '',
  -- Where this text came from. Empty (the overwhelming default) means the
  -- document's own words. 'identity' means a MODEL wrote it — the generated
  -- caption and summary, indexed so a query for "purchase and sale agreement"
  -- can rank a document whose body never says it.
  --
  -- The column exists so those two can never be confused. A hit on a paraphrase
  -- is not a hit on the instrument, and a person quoting one has quoted nothing,
  -- so search marks it and every path that REASSEMBLES a document (get_document,
  -- TruePages, the transcription export, the pool) filters it out. Adding
  -- generated text to `fragments` without this column would put a machine's
  -- words inside the document's text with nothing able to tell them apart.
  origin TEXT NOT NULL DEFAULT '',
  -- References for origin='question' fragments: a JSON array of
  -- {"page":N,"ord":N,"quote":"..."} locating the document fragments the
  -- question is answered from. Empty ('') for every other fragment. Held
  -- here, NOT in `text`, so the FTS triggers (which index only `text`) never
  -- make a quoted span searchable: the question is findable by its own
  -- words, and the evidence it cites is not double-counted as the
  -- document's words.
  refs TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS fragments_doc ON fragments(doc_id);
CREATE VIRTUAL TABLE IF NOT EXISTS fragments_fts USING fts5(
  text, content='fragments', content_rowid='id', tokenize='porter unicode61'
);
CREATE TRIGGER IF NOT EXISTS fragments_ai AFTER INSERT ON fragments BEGIN
  INSERT INTO fragments_fts(rowid, text) VALUES (new.id, new.text);
END;
CREATE TRIGGER IF NOT EXISTS fragments_ad AFTER DELETE ON fragments BEGIN
  INSERT INTO fragments_fts(fragments_fts, rowid, text) VALUES ('delete', old.id, old.text);
END;
-- OF text: the mirror holds only the text, and an update of any other column
-- (content_id, origin) must not rewrite the FTS row. migrate() replaces the
-- older trigger that fired on every update.
CREATE TRIGGER IF NOT EXISTS fragments_au AFTER UPDATE OF text ON fragments BEGIN
  INSERT INTO fragments_fts(fragments_fts, rowid, text) VALUES ('delete', old.id, old.text);
  INSERT INTO fragments_fts(rowid, text) VALUES (new.id, new.text);
END;
CREATE TABLE IF NOT EXISTS fragment_vectors (
  fragment_id INTEGER PRIMARY KEY REFERENCES fragments(id) ON DELETE CASCADE,
  dim         INTEGER NOT NULL,
  vec         BLOB NOT NULL
);
CREATE TABLE IF NOT EXISTS ingest_jobs (
  id          INTEGER PRIMARY KEY,
  url         TEXT NOT NULL,
  title       TEXT NOT NULL DEFAULT '',
  state       TEXT NOT NULL DEFAULT 'pending',
  error       TEXT NOT NULL DEFAULT '',
  fragments   INTEGER NOT NULL DEFAULT 0,
  mode        TEXT NOT NULL DEFAULT '',
  enqueued_at INTEGER NOT NULL,
  started_at  INTEGER NOT NULL DEFAULT 0,
  finished_at INTEGER NOT NULL DEFAULT 0,
  -- The process that claimed this job. A 'running' row outlives the process that
  -- owned it: kill the daemon mid-ingest and the row says running forever, so the
  -- queue reports work in flight that nothing is doing. Recording the owner lets
  -- a fresh daemon tell its own jobs from a dead one's and abort the orphans.
  owner_pid   INTEGER NOT NULL DEFAULT 0,
  -- Which scheduling lane runs this job: 'heavy' (vision/OCR, one GPU slot) or
  -- 'light' (everything else). Guessed from the URL at enqueue and corrected by
  -- the worker once it has routed the bytes. See lane.go.
  --
  -- Stored rather than recomputed so the claim is one indexed query per lane,
  -- and so the correction survives: a file that turned out to be a scan is
  -- claimed by the right lane on a retry.
  lane        TEXT NOT NULL DEFAULT '',
  -- LLM token spend of the run that finished this row (tokentally.go). 0/0 is
  -- "no usage reported", which the savings report keeps as a proxy estimate;
  -- token_estimated says whether any of the count was one (the "embed" role
  -- reports ceil(bytes/4), since agentkit discards the embed response's usage).
  token_input   INTEGER NOT NULL DEFAULT 0,
  token_output  INTEGER NOT NULL DEFAULT 0,
  token_estimated INTEGER NOT NULL DEFAULT 0
);
-- NOTE: the index on (state, lane, id) is created in migrate(), NOT here.
-- This file runs BEFORE migrate on every open, and on an existing database
-- CREATE TABLE IF NOT EXISTS is a no-op — so the table still lacks `lane` at
-- this point and an index naming it fails the whole schema apply. It did: every
-- daemon with an existing index crash-looped on "no such column: lane".
CREATE INDEX IF NOT EXISTS ingest_jobs_state ON ingest_jobs(state, id);
CREATE TABLE IF NOT EXISTS job_stages (
  id      INTEGER PRIMARY KEY,
  job_id  INTEGER NOT NULL REFERENCES ingest_jobs(id) ON DELETE CASCADE,
  seq     INTEGER NOT NULL,
  name    TEXT NOT NULL,
  engine  TEXT NOT NULL DEFAULT '',
  state   TEXT NOT NULL DEFAULT 'done',
  detail  TEXT NOT NULL DEFAULT '',
  at      INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS job_stages_job ON job_stages(job_id, seq);
-- Page-level OCR cache, keyed by the SHA-256 of the PAGE IMAGE.
--
-- An ingest that fails on page 31 of 33 used to discard the thirty pages it had
-- already transcribed, and the retry started again from page 1. Measured on a
-- real corpus: every document over 20 pages failed that way and none ever
-- completed, because ~33 requests is enough exposure that one upstream blip is
-- near-certain, and a blip killed the whole document.
--
-- Keyed on the image bytes rather than on (document, page) deliberately. It is
-- exactly the input the model saw, so it is correct across a renamed or moved
-- file, and it MISSES when the page actually changes — which is when re-reading
-- is the right answer. A page that renders differently is a different page.
-- Per-index settings that are DISCOVERED rather than configured.
--
-- The embed model's input limit is the case this exists for. It is a property of
-- the endpoint, not a preference, and getting it wrong is invisible until a
-- document fails: fragments defaulted to 9000 characters with nothing checking
-- them against what the model would actually accept, and the first symptom was a
-- 500 about batch sizes that named nothing about fragments.
--
-- Keyed by model, so swapping the embed model re-probes instead of reusing a
-- number that was true of a different model.
CREATE TABLE IF NOT EXISTS index_meta (
  key        TEXT PRIMARY KEY,
  value      TEXT NOT NULL DEFAULT '',
  updated_at INTEGER NOT NULL DEFAULT 0
);

-- Page readings: every version of what a page says, newest not overwriting old.
--
-- A machine read is a reading. A person's correction is another reading of the
-- same page, and recording it must not erase what it replaced: the old text is
-- what the index held when a document was cited, it is what a stale quotation
-- elsewhere still matches, and "the OCR read 2015031104 for 201503110045" is
-- itself evidence of how far this sheet can be trusted.
--
-- So readings accumulate as ROWS. Exactly one per (doc,page) is active; the
-- rest are superseded and kept. Projected from raglit-audit.jsonl, which is the
-- record — this table is the queryable view of it, and can be rebuilt.
CREATE TABLE IF NOT EXISTS page_readings (
  id         INTEGER PRIMARY KEY,
  doc        TEXT NOT NULL,
  page       INTEGER NOT NULL,
  seq        INTEGER NOT NULL DEFAULT 0,   -- 1,2,3… order the readings arrived
  text       TEXT NOT NULL,
  source     TEXT NOT NULL DEFAULT '',     -- 'machine' | 'corrected'
  -- WHO read it. source says whether a machine or a person produced the reading;
  -- these say WHICH. A corpus read by three different engines over a year — a
  -- text layer, tesseract, a vision model, and tomorrow a different vision model
  -- — cannot answer "how far do I trust this page" without them, and "machine"
  -- covers all of it equally.
  --
  -- engine is the reader ('vision' | 'tesseract' | 'paddleocr' | 'text-layer');
  -- model is the specific thing behind it (a model id for a VLM, the engine's
  -- own name otherwise). For a person's correction both are empty and read_by
  -- carries the answer.
  engine     TEXT NOT NULL DEFAULT '',
  model      TEXT NOT NULL DEFAULT '',
  -- strategy is the name of the ocr_strategy the read was made under
  -- (indexes.<name>.ocr_strategy, else the project default). Empty when no
  -- strategy is named, and for readings recorded before this column existed.
  strategy   TEXT NOT NULL DEFAULT '',
  note       TEXT NOT NULL DEFAULT '',     -- how it was established
  -- The document's content_hash at removal time, stamped on person-made
  -- readings retained by DeleteDocument. Empty for a reading that has never
  -- been retained; the re-ingest path compares a new content_hash against
  -- this stamp to decide whether a retained reading still applies.
  content_hash TEXT NOT NULL DEFAULT '',
  read_by    TEXT NOT NULL DEFAULT '',
  read_at    TEXT NOT NULL DEFAULT '',
  active     INTEGER NOT NULL DEFAULT 0,   -- exactly one per (doc,page)
  UNIQUE(doc, page, seq)
);
CREATE INDEX IF NOT EXISTS page_readings_doc ON page_readings(doc, page, seq);
CREATE INDEX IF NOT EXISTS page_readings_active ON page_readings(doc, page) WHERE active = 1;

-- A verdict is a person ruling on one claim a machine made.
--
-- The same discipline as page_readings, one level up: rows accumulate, nothing
-- is rewritten, and the jsonl beside the asset stays the record this projects.
-- A ruling cannot be recomputed, so it has to outlive a reindex and reach the
-- other machines; sqlite is the queryable view and can be rebuilt from the log.
--
-- Keyed by attest's CONTENT-ADDRESSED unit id, not by a page or an offset. That
-- is what makes a re-read safe: a unit's id is a digest of its locator, text and
-- evidence, so changing any of them mints a new unit and the old verdicts stay
-- pinned to units that no longer exist. Those orphans are KEPT and are not
-- rebound. Rebinding would silently carry a confirmation across a change in the
-- words it confirmed, which is the one thing this whole table exists to prevent.
--
-- So "how much of this document is reviewed" is never the row count here. It is
-- a join against the CURRENT reading, and a re-read correctly shows the work as
-- undone rather than inherited.
--
-- No `active` column, unlike page_readings. Entries are not versions of one
-- another: a later `retract` does not replace an earlier `confirmed` row, it is
-- another fact about the same unit, and attest.Resolve folds the ordered log
-- into a state. Storing a winner here would duplicate that logic in SQL and let
-- the two disagree.
CREATE TABLE IF NOT EXISTS attestations (
  id         INTEGER PRIMARY KEY,
  doc        TEXT NOT NULL,
  seq        INTEGER NOT NULL,             -- position in the asset's log, 1,2,3…
  unit       TEXT NOT NULL DEFAULT '',     -- attest unit id; empty for a blanket
  kind       TEXT NOT NULL,                -- confirmed|corrected|affirmed|unclear|unsupported|retract|resegment
  blanket    INTEGER NOT NULL DEFAULT 0,   -- covers every unit unruled earlier in the log
  text       TEXT NOT NULL DEFAULT '',     -- correction; empty means not disputed
  label      TEXT NOT NULL DEFAULT '',
  note       TEXT NOT NULL DEFAULT '',     -- the reason
  statement  TEXT NOT NULL DEFAULT '',     -- the terms a blanket affirmation was made under, verbatim
  payload    TEXT NOT NULL DEFAULT '',     -- resegment units/supersedes, as JSON
  ruled_by   TEXT NOT NULL DEFAULT '',     -- the PERSON, self-declared
  auth       TEXT NOT NULL DEFAULT '',     -- the authenticated account, from the host
  ruled_at   TEXT NOT NULL DEFAULT '',     -- RFC3339
  UNIQUE(doc, seq)
);
CREATE INDEX IF NOT EXISTS attestations_doc ON attestations(doc, seq);
CREATE INDEX IF NOT EXISTS attestations_unit ON attestations(doc, unit);

CREATE TABLE IF NOT EXISTS ocr_page_cache (
  img_sha    TEXT PRIMARY KEY,
  engine     TEXT NOT NULL DEFAULT '',
  text       TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS ocr_pages (
  doc_id     INTEGER NOT NULL REFERENCES documents(id) ON DELETE CASCADE,
  page       INTEGER NOT NULL,
  engine     TEXT NOT NULL DEFAULT '',
  model      TEXT NOT NULL DEFAULT '',   -- the model behind the engine, when it has one
  -- The resolution this page was RENDERED at, which decides what any reader can
  -- possibly see. Measured on a record of survey whose lettering is ~3.6pt: at
  -- 200 the certificate number reads 201364, at 400 it reads 20123169. Recorded
  -- because "why is this page wrong" is unanswerable afterwards without it.
  dpi        INTEGER NOT NULL DEFAULT 0,
  image_path TEXT NOT NULL DEFAULT '',
  -- How much of this page a model DESCRIBED rather than transcribed, in
  -- characters of indexable text. Written at ingest, when the layout markup that
  -- says so still exists; nothing can recover it afterwards, because the index
  -- holds the flattened text. Two counts, not a percentage, so a document sums
  -- them exactly instead of averaging averages.
  text_chars      INTEGER NOT NULL DEFAULT 0,
  described_chars INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (doc_id, page)
);
-- Media objects: figures/diagrams explained into a fragment. A figure's DESCRIPTION
-- rides the surrounding prose inline (so it indexes as text with no new infra); a
-- media row anchors the figure to the fragment holding that description and points
-- at its image, so a search hit arrives with its figures attached. image_path is
-- the figure crop where one exists, else the WHOLE PAGE image (still beats none).
-- bbox is a "x,y,w,h" string (empty when only a page-level image is known).
CREATE TABLE IF NOT EXISTS media (
  id          INTEGER PRIMARY KEY,
  doc_id      INTEGER NOT NULL REFERENCES documents(id) ON DELETE CASCADE,
  page        INTEGER NOT NULL DEFAULT 0,
  ord         INTEGER NOT NULL DEFAULT 0,
  kind        TEXT NOT NULL DEFAULT 'figure',
  image_path  TEXT NOT NULL DEFAULT '',
  bbox        TEXT NOT NULL DEFAULT '',
  description TEXT NOT NULL DEFAULT '',
  fragment_id INTEGER REFERENCES fragments(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS media_doc ON media(doc_id);
CREATE INDEX IF NOT EXISTS media_frag ON media(fragment_id);
-- One embedding per figure, so figures are retrievable at figure grain. space
-- records which tower produced it: 'text' (the description, in the SAME space as
-- fragment_vectors — so a text query can cosine against it) or 'image' (a CLIP-
-- style image embedding, a DIFFERENT space — not comparable to a text query, kept
-- for a future image-query path). A text-query figure search uses space='text'.
CREATE TABLE IF NOT EXISTS media_vectors (
  media_id INTEGER PRIMARY KEY REFERENCES media(id) ON DELETE CASCADE,
  dim      INTEGER NOT NULL,
  vec      BLOB NOT NULL,
  space    TEXT NOT NULL DEFAULT 'text'
);
-- Shingle sketches — near-duplicate and containment detection at PAGE grain.
--
-- Stored rather than recomputed for the same reason fragments are: the question
-- "is this upload something we already hold?" is asked on every upload, and
-- answering it by re-folding and re-shingling every indexed document reads the
-- whole corpus each time.
--
-- No migration step is needed and none was added: store.go applies this file with
-- CREATE TABLE IF NOT EXISTS on every Open, so an existing index grows these
-- tables on next use with no rows in them. migrate() exists only for new COLUMNS
-- on existing tables, which ALTER cannot do idempotently. An index that predates
-- this is not wrong, only unsketched — `similar` reports which documents have no
-- sketch rather than treating an absent sketch as "nothing similar", because
-- those two answers lead a person to opposite conclusions.
--
-- PAGE grain, not fragment grain, and not document grain. Document grain cannot
-- express "pages 12-14 of X are pages 1-3 of Y", which is the actionable finding.
-- Fragment grain cannot either: a fragment is a ~9000-character window snapped to
-- the source's own offsets, so the same passage at a different offset in another
-- document falls in a different window. A page is the unit a person cites.
CREATE TABLE IF NOT EXISTS shingle_pages (
  doc_id  INTEGER NOT NULL REFERENCES documents(id) ON DELETE CASCADE,
  page    INTEGER NOT NULL,
  chars   INTEGER NOT NULL DEFAULT 0,  -- folded length; tells a blank page from a short one
  -- total is the count of DISTINCT shingles on the page: the denominator of
  -- containment. shingle_index holds only a 1-in-N sample, which makes |A∩B|
  -- estimable and would make |A| unrecoverable, so the size is stored separately.
  total   INTEGER NOT NULL DEFAULT 0,
  sampled INTEGER NOT NULL DEFAULT 0,  -- how many of them are in shingle_index
  -- recipe pins the fold/shingle parameters this row was built under, mirroring
  -- documents.frag_recipe and for the same reason: a width change should mark
  -- exactly the documents that need re-sketching, not invalidate the index.
  recipe  TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (doc_id, page)
);

-- The inverted index: which pages carry a given sampled shingle.
--
-- hash leads the primary key and there is no rowid, so probing by hash is a
-- covering range scan with no secondary index to keep. hash is stored as SQLite's
-- signed INTEGER — a uint64 is written by reinterpreting its bits, and read back
-- the same way. Storing the decimal string instead was tried first and made the
-- table four times larger for no benefit.
CREATE TABLE IF NOT EXISTS shingle_index (
  hash   INTEGER NOT NULL,
  doc_id INTEGER NOT NULL REFERENCES documents(id) ON DELETE CASCADE,
  page   INTEGER NOT NULL,
  PRIMARY KEY (hash, doc_id, page)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS shingle_index_doc ON shingle_index(doc_id);

-- Captioning work, queued and durable (identity.go, identityqueue.go).
--
-- Asking a model what a document IS is one bounded call per document, and a
-- corpus is hundreds of them. Run from a command they live in that command: kill
-- the terminal and the remaining work is gone, and nothing else can see what is
-- outstanding. Run them all at once and they crowd an endpoint that serves two
-- requests at a time — the ingest pipeline is competing for the same two.
--
-- So the work is ROWS. Enqueueing is instant and durable, a worker drains them
-- at the endpoint's real concurrency, and a machine that dies mid-sweep resumes
-- where it stopped rather than starting over.
--
-- One row per path (UNIQUE), re-enqueued by resetting it: two pending captions
-- for one document is one wasted model call, and this is exactly the case where
-- somebody re-runs the sweep because they cannot remember whether it finished.
CREATE TABLE IF NOT EXISTS identity_jobs (
  id          INTEGER PRIMARY KEY,
  path        TEXT NOT NULL UNIQUE,
  state       TEXT NOT NULL DEFAULT 'pending',  -- pending|running|done|error
  force       INTEGER NOT NULL DEFAULT 0,       -- replace a machine caption that exists
  -- mode: WHICH ask this job is. 'identity' is the whole caption; 'tags' asks
  -- for tags and leaves the caption alone (the backfill for a corpus captioned
  -- before tags existed, where re-running the whole identity would rewrite
  -- hundreds of names that were already right); 'fields' fills out the schema
  -- of the document type it resolved as.
  --
  -- One column rather than a flag per ask: three asks are three states, and two
  -- booleans are four.
  mode        TEXT NOT NULL DEFAULT 'identity',  -- identity|tags|fields
  error       TEXT NOT NULL DEFAULT '',
  enqueued_at INTEGER NOT NULL,
  started_at  INTEGER NOT NULL DEFAULT 0,
  finished_at INTEGER NOT NULL DEFAULT 0,
  owner_pid   INTEGER NOT NULL DEFAULT 0        -- the claiming process; see reclaim
);
CREATE INDEX IF NOT EXISTS identity_jobs_state ON identity_jobs(state, id);

-- Document types: the schemaed documents of THIS index.
--
-- Some documents are forms. A receipt, a work order, a lab report and a bill
-- each have the same fields every time, and a corpus of them is worth far more
-- as records than as prose — but which fields, and what they are called, is a
-- property of the corpus and not of raglit. So the vocabulary is per-index and
-- open-ended: a person registers a type, and every document that resolves as
-- one is asked to fill out its schema.
--
-- `schema` is a JSON Schema object (the `parameters` of a tool call). `prompt`
-- is the extraction instruction that goes with it — the two travel together
-- because a schema without the reading instructions produces a filled-in form
-- of confident guesses.
--
-- `gold` is the documents the schema was PROPOSED from (ProposeDocType), kept
-- so a later revision can be judged against the same examples rather than
-- against whatever is at hand.
CREATE TABLE IF NOT EXISTS doc_types (
  id          INTEGER PRIMARY KEY,
  name        TEXT NOT NULL UNIQUE,
  description TEXT NOT NULL DEFAULT '',   -- one line: how to recognise one
  prompt      TEXT NOT NULL DEFAULT '',   -- how to read the fields out
  schema      TEXT NOT NULL DEFAULT '{}', -- JSON Schema for the fields
  gold        TEXT NOT NULL DEFAULT '[]', -- JSON array of the paths it was proposed from
  model       TEXT NOT NULL DEFAULT '',   -- which model proposed it
  created_at  INTEGER NOT NULL DEFAULT 0,
  updated_at  INTEGER NOT NULL DEFAULT 0
);

-- What a document's schema says, filled out. One row per document, replaced
-- rather than accumulated — the same rule the identity fragment follows, and
-- for the same reason.
--
-- `text_hash` fingerprints the text the fields were read from, so a corrected
-- transcript can be told from one nothing has touched. `source` is 'machine' or
-- 'person'; a person's extraction is never regenerated over.
CREATE TABLE IF NOT EXISTS doc_fields (
  doc_id    INTEGER PRIMARY KEY REFERENCES documents(id) ON DELETE CASCADE,
  type      TEXT NOT NULL DEFAULT '',
  fields    TEXT NOT NULL DEFAULT '{}',
  source    TEXT NOT NULL DEFAULT '',
  model     TEXT NOT NULL DEFAULT '',
  at        INTEGER NOT NULL DEFAULT 0,
  text_hash TEXT NOT NULL DEFAULT '',
  -- The TYPE DEFINITION these fields were read under, hashed (DocType.Hash).
  --
  -- A schema is edited — a field added, a description sharpened, the reading
  -- instructions corrected because the first hundred extractions got a column
  -- wrong — and every extraction already made answers the OLD questions. There
  -- is no way to tell from the row: it has the right type name and a plausible
  -- record in it, and the field somebody added is simply absent, which is
  -- indistinguishable from a document that did not state it.
  --
  -- Empty means unknown — written before this column existed. Treated as stale,
  -- for the reason gen_text_hash is: it is exactly as trustworthy as an
  -- unverified one.
  type_hash TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS doc_fields_type ON doc_fields(type);

-- Branch storage: a tombstone marks a PARENT document path as deleted-in-branch,
-- so the parent's version does not show through the branch-over-parent overlay.
-- Present in every index (harmless for non-branch indexes).
CREATE TABLE IF NOT EXISTS tombstones (
  path TEXT PRIMARY KEY
);

-- Documents ruled OUT of the corpus, with the grounds.
--
-- A projection of doc.withdraw events in raglit-audit.jsonl, which is the source
-- of record; this table exists because the two consumers cannot read the trail.
-- The worker has to refuse a withdrawn path at INGEST — otherwise the next file
-- change re-adds it and the decision lasts until the next sweep — and search has
-- to answer with the reason rather than with nothing.
--
-- The reason is NOT NULL and checked non-empty by the writer. A withdrawal
-- without grounds is a delete with extra steps: the document is gone, nothing
-- says why, and the next reader re-ingests it.
CREATE TABLE IF NOT EXISTS withdrawals (
  path       TEXT PRIMARY KEY,
  reason     TEXT NOT NULL,
  by_who     TEXT NOT NULL DEFAULT '',
  at         TEXT NOT NULL DEFAULT ''
);

-- What a PERSON knows about a document that the machine could not read off it.
--
-- Distinct from the three things that already exist here, and the differences
-- are the reason it is its own table. A document's identity (documents.gen_*)
-- says what it IS. An attestation rules on a claim the machine made. A page
-- reading is a transcription. A note is none of those — it is context somebody
-- carries in their head, and until there was somewhere to put it, it stayed
-- there and left the corpus lying.
--
-- page is NULLABLE: NULL is a note about the whole document, a number anchors it
-- to one page. A bundle is not one thing — "the second exhibit starts here" is
-- about page 40, and filing it against the document loses the only part that
-- made it useful.
--
-- Keyed by doc_id, which SURVIVES A RE-INGEST: ingest upserts documents by path
-- (ON CONFLICT(path) DO UPDATE), so the row id is stable across re-reads and
-- re-fragmentation. The cascade fires only on an explicit DELETE FROM documents
-- — a forget — and that is correct: a note about a document nobody is keeping is
-- a note about nothing.
--
-- Not a projection of an audit trail, unlike attestations and withdrawals. A
-- note is not a ruling and nothing downstream has to replay it, so this table is
-- the record rather than a queryable view of one.
CREATE TABLE IF NOT EXISTS document_notes (
  id         INTEGER PRIMARY KEY,
  doc_id     INTEGER NOT NULL REFERENCES documents(id) ON DELETE CASCADE,
  page       INTEGER,                     -- NULL = the whole document
  body       TEXT NOT NULL,
  author     TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL DEFAULT ''     -- RFC3339
);
CREATE INDEX IF NOT EXISTS document_notes_doc ON document_notes(doc_id, page, id);

-- ===== readings: what a document IS a reading OF =====
--
-- A source can be read more than once, and the readings are not equal. A hearing
-- recording has a machine transcript from oidio and, later, one whose speaker
-- attribution a person ruled on; a scanned sheet has a whole-page read and a
-- region descent; a bundle of SMS screenshots has the frames and the compiled
-- PDF. Before this the index held them as unrelated documents, so the same
-- 40,000-character hearing appeared twice in search and nothing said which one
-- could be quoted.
--
-- Keyed on the SOURCE'S CONTENT, not its path, which is attest's rule and the
-- right one: "a re-encoded recording or a re-scanned page is a different asset
-- wearing the same filename, and verdicts recorded against the old one do not
-- transfer."
--
-- A TABLE rather than columns on documents, because the number of readings is
-- open-ended -- a re-read, a correction, a second model, a region descent -- and
-- a fixed set of columns would have to be widened every time somebody read a
-- source a new way.
--
-- What is NOT here: which reading is authoritative. That is a ruling, it cannot
-- be recomputed from the corpus, and it lives with the other rulings beside the
-- documents (judgements.go) rather than in this index, which is derived and
-- thrown away by a reindex.
CREATE TABLE IF NOT EXISTS readings (
  id            INTEGER PRIMARY KEY,
  -- The asset this reads. sha256 of the SOURCE bytes; empty when the producer
  -- could not say, which is a fact worth storing rather than a row worth
  -- refusing -- see oidio's diarized.json, which names no media at all.
  source_sha256 TEXT NOT NULL DEFAULT '',
  -- Where the source was when this reading was made. For display and for
  -- re-deriving the digest; never for identity.
  source_path   TEXT NOT NULL DEFAULT '',
  -- The document holding this reading's text.
  doc_path      TEXT NOT NULL,
  -- How the text was produced: oidio-asr | vision-ocr | text-layer | region |
  -- pandoc | email-mime | compiled | verbatim.
  method        TEXT NOT NULL DEFAULT '',
  -- machine | adapted | attested. What a reader may do with it.
  level         TEXT NOT NULL DEFAULT 'machine',
  -- The model or tool, and who ruled on it when a person did.
  produced_by   TEXT NOT NULL DEFAULT '',
  ruled_by      TEXT NOT NULL DEFAULT '',
  at            INTEGER NOT NULL DEFAULT 0,
  -- The reading ITSELF, so it needs no file.
  --
  -- This is the point of the table. oidio leaves five artifacts beside a
  -- recording -- diarized.json, truth.json, speakers.json, a transcript and a
  -- verified transcript -- and raglit indexed two of them as unrelated
  -- documents. Held here instead, a source has one document and N readings, and
  -- nothing has to be written into somebody's evidence tree for a reading to
  -- exist, be searched, or be compared with another.
  --
  -- text is what gets indexed when this reading governs. data is the structured
  -- form the text was rendered from -- diarized turns with speakers and time
  -- spans -- which is what a player seeks with and what attestation attaches to.
  -- Empty data is normal: a page transcription has no structure worth keeping
  -- beyond its text.
  text          TEXT NOT NULL DEFAULT '',
  data          TEXT NOT NULL DEFAULT '',
  -- What a person has RULED ON, per facet: {"speaker":100}. See trust.go.
  --
  -- Per facet because that is how ruling happens. Somebody checks the speaker
  -- attribution of a hearing, or corrects the wording of a page, and almost
  -- never both -- oidio's verified transcripts say so on their face: attribution
  -- ruled on, "the WORDS are unverified". A single verified flag would assert
  -- the opposite of what the file it came from says.
  ruled         TEXT NOT NULL DEFAULT '',
  -- Whether this reading DESCRIBES its source rather than transcribing it: a
  -- model's account of what a photograph shows. A claim about subject, not text,
  -- and the least certain thing the corpus holds.
  describes     INTEGER NOT NULL DEFAULT 0,
  -- How much of this reading is the model DESCRIBING rather than transcribing,
  -- 0-100. A flag could not say it: a screenshot is both, and calling such a
  -- page pure transcription overstates its text and hides its subject.
  described_pct INTEGER NOT NULL DEFAULT 0,
  UNIQUE(doc_path)
);
CREATE INDEX IF NOT EXISTS readings_source ON readings(source_sha256);
