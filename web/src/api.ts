// The daemon's JSON surface, as the page sees it.
//
// Everything is same-origin and relative — the bundle is served by the daemon it
// talks to, so there is no base URL to configure and no CORS to negotiate.

// ApiError carries the status, because several callers need to tell one refusal
// from another — a 404 from the review mount means "nothing has read this yet",
// which is a state to explain rather than an error to report.
export class ApiError extends Error {
  status: number;
  constructor(message: string, status: number) {
    super(message);
    this.status = status;
  }
}

// The daemon answers failures with huma's ErrorModel. Rendering that JSON at a
// person is what the review page was doing: a reader clicked a tab and got
// `{"$schema":"…/ErrorModel.json","title":"Not Found",…}`, which reads as the UI
// being broken rather than as an answer about their document.
async function fail(r: Response): Promise<never> {
  const body = await r.text();
  let msg = body || String(r.status);
  try {
    const j = JSON.parse(body) as { title?: string; detail?: string };
    msg = j.detail || j.title || msg;
  } catch {
    // Not JSON — a plain-text error from one of the non-huma routes. Use it.
  }
  throw new ApiError(msg, r.status);
}

// Query values the URL can carry; an object here would serialize as "[object Object]".
type QueryParams = Record<string, string | number | boolean | null | undefined>;

export async function getJSON<T>(path: string, params?: QueryParams): Promise<T> {
  const r = await fetch(path + qs(params));
  if (!r.ok) return fail(r);
  return (await r.json()) as T;
}

export async function postJSON<T>(
  path: string,
  params?: QueryParams,
  body?: unknown,
): Promise<T> {
  const r = await fetch(path + qs(params), {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body ?? {}),
  });
  if (!r.ok) return fail(r);
  // A 204 has no body to parse, and several of these operations answer with one.
  if (r.status === 204) return undefined as T;
  const text = await r.text();
  return (text ? JSON.parse(text) : undefined) as T;
}

function qs(params?: QueryParams): string {
  if (!params) return "";
  const u = new URLSearchParams();
  for (const [k, v] of Object.entries(params)) {
    if (v === undefined || v === null || v === "") continue;
    u.set(k, String(v));
  }
  const s = u.toString();
  return s ? "?" + s : "";
}

// ── shapes ────────────────────────────────────────────────────────────────
// Only the fields the page reads. The daemon's OpenAPI document is the full
// contract; mirroring all of it here would be a second copy to keep in step.

// A display path is a document's path RELATIVE to its index root
// (cmd/raglit/docroot.go): "records/2010-westview-survey.pdf". A document kept in
// raglit's own storage (an extracted attachment, an upload) is not under the
// root and is spelled "@attachments/<archive dir>/<file>". Every document
// endpoint accepts a display path back, so the absolute path never needs to
// reach the page — not in text, not in a URL.

export type TagCount = { tag: string; count: number };

export type IndexInfo = {
  name: string;
  documents?: number;
  fragments?: number;
  // The directory display paths are relative to. Absent for an index with no
  // corpus documents. For trimming paths the daemon did NOT already relativize
  // (problem subjects, job URLs); never render it as page text.
  root?: string;
  about?: string;
  about_stale?: boolean;
  kinds?: TagCount[];
  content?: TagCount[];
  roles?: TagCount[];
  // Search by meaning (vec/hybrid) can run: the daemon has an embedding model.
  meaning?: boolean;
  // The index runs no work; jobs queue and run on resume.
  paused?: boolean;
  // On-disk size of the index directory, bytes.
  bytes?: number;
  // The index's registered document types and how many documents resolved as each.
  types?: FieldsCoverage[];
};

// One scheduling lane's share of the queue. Lanes no longer SCHEDULE anything —
// admission is per model (see ModelChannel) — but the classification is still
// recorded per job and still answers "is this queue scans or text files", which
// "12 pending" cannot.
export type LaneStatus = {
  pending?: number;
  running?: number;
  slots?: number;
};

// One model's admission channel. The width is LEARNED: a model starts at one
// slot and widens only while calls succeed, halving whenever the server pushes
// back. Shown because a learned number nobody can see is indistinguishable from
// a bug — a model sitting at 1 with a high 429 count is throttled, not broken.
export type ModelChannel = {
  model: string;
  width?: number;
  in_flight?: number;
  peak?: number;
  calls?: number;
  n_429?: number;
  chilled?: boolean;
};

// ── mail archives ─────────────────────────────────────────────────────────
// The index holds one message per page with four headers kept and the rest
// counted, which is the right transcription and unreadable as a conversation.
// /api/email re-reads the archive and returns the structure that was flattened.

export type EmailHeader = { name: string; value: string };

export type EmailAttachment = {
  name: string;
  mime?: string;
  size?: number;
  sum?: string;
  // The extracted file beside the archive, when extraction ran. EMPTY means the
  // attachment was seen and not extracted — a different fact from "there is no
  // attachment", and the two must not render alike.
  path?: string;
};

export type EmailMessage = {
  // The page this message occupies in the indexed document, so a search
  // citation and the thread agree about which message is which.
  page: number;
  // Enclosure: 0 is a message in the archive, 1 is one forwarded inside it.
  depth: number;
  from?: string;
  to?: string;
  cc?: string;
  date?: string;
  subject?: string;
  headers?: EmailHeader[];
  body?: string;
  attachments?: EmailAttachment[];
  notes?: string[];
};

export const getEmailThread = (index: string, path: string) =>
  getJSON<{ path: string; messages: EmailMessage[] }>("/api/email", { index, path });

// Whether a document is one /api/email can read. The daemon refuses anything
// else, so asking first is what keeps a 400 out of the document view.
export const isMailArchive = (path: string) => /\.(eml|mbox)$/i.test(path);

export const listChannels = () =>
  getJSON<{ channels: ModelChannel[] }>("/api/channels");

export type StatusSnapshot = {
  documents?: number;
  fragments?: number;
  pending?: number;
  running?: number;
  done?: number;
  failed?: number;
  jobs_per_min?: number;
  lanes?: Record<string, LaneStatus>;
  // finished_at of the most recent completed ingest job, unix nanoseconds.
  last_ingest_at?: number;
};

// One stage of an ingest, as the pipeline recorded it: fetch → extract → ocr →
// segment → embed → commit, each with what it did and whether it survived.
//
// This is where a job's actual account lives — "23 page(s): 0 text-layer, 23
// scanned", "SALVAGED: 1 of 23 page(s) unread (p9)", the endpoint's verbatim
// 503. The daemon has always returned it and nothing rendered it, so a health
// row could name a bad ingest and offer no way to see what went wrong.
export type JobStage = {
  // The row's own id — the only stable key a stage has. seq is NOT unique within
  // a job: a retry appends a second run under the same job_id with seq
  // restarting at 1, so seq alone names several different rows.
  id: number;
  seq: number;
  name: string;
  engine?: string;
  state: string; // done | warn | error | skip
  detail?: string;
  at?: number;
};

// The field names ARE the daemon's (raglit.JobInfo). They were guessed once —
// `target` and `detail`, neither of which the API has ever returned — and the
// Target column rendered blank on every row for as long as the table existed.
export type Job = {
  id: number;
  url: string;
  title?: string;
  state: string;
  mode?: string;
  lane?: string;
  fragments?: number;
  error?: string;
  enqueued_at?: number;
  started_at?: number;
  finished_at?: number;
  eta_seconds?: number;
  stages?: JobStage[];
};

export type DocumentRow = {
  // The INDEXED path (absolute). An identity to join on, not for display.
  path: string;
  // Display path, relative to the index root ("@…" for raglit's storage). Use
  // this in text and in routes; every document endpoint accepts it.
  rel: string;
  title?: string; // the filename as ingested
  fragments?: number; // passages
  pages?: number;
  vision?: number; // scanned pages read by a vision model
  frag_mode?: string; // "llm-seg" | "text-overlap"
  engines?: Record<string, number>;
  added_at?: number; // ingest time, unix NANOseconds
  src_size?: number; // source file bytes; absent when unknown
  src_mtime?: number; // source file modified time, unix SECONDS; absent when unknown
  // What the document IS (identity.go). Empty when nobody has said.
  gen_name?: string; // generated (or corrected) title
  gen_kind?: string; // correspondence | court filing | deed | …
  gen_source?: string; // "machine" | "person"
  gen_summary?: string; // generated summary — AI text, not the document's
  gen_model?: string; // model that wrote it; empty for a person's
  gen_content_tags?: string[];
  gen_role_tags?: string[];
  gen_doc_type?: string; // the index's registered doc type this resolved as; "" for none
  coverage?: {
    // Presence marks, each independent of the rest (review.go DocCoverage).
    captioned: boolean;
    tagged: boolean;
    typed: boolean;
    extracted: boolean;
    attested: boolean;
  };
  // gen_name / gen_kind again, under the names a search Hit uses.
  name?: string;
  kind?: string;
};

export type Hit = {
  // Which index the hit came from. Always present, and it MATTERS once a search
  // can span more than one: a project search returns hits from several indexes
  // and each result must link into the one it actually came from, not into the
  // scope that was searched.
  index?: string;
  doc_id: string; // the INDEXED path (absolute) — identity, not display
  rel?: string; // display path, relative to `root`; use in text and routes
  root?: string;
  title?: string; // filename (falls back to the path)
  // What the document IS: generated or corrected title and kind. Prefer `name`
  // over `title` when present; `name_source` is "machine" | "person" and
  // `name_model` is the model that wrote a machine title.
  name?: string;
  kind?: string;
  name_source?: string;
  name_model?: string;
  score?: number; // ranking score; the list order IS the ranking
  snippet?: string;
  /** Identity hits: the generated summary alone (no labels). */
  summary?: string;
  page?: number;
  // Whose words these are. Empty = the document's own, transcribed. "identity" =
  // a generated caption. "described" = a model's account of an IMAGE — the 700
  // words a vision model writes about a photograph, naming a car's make and its
  // licence plate, none of which anybody wrote down. Generated hits rank in the
  // same list on purpose (it is the only way a photograph is findable at all),
  // so the RENDERER is what keeps them from being read as the record.
  origin?: string;
};

// ── projects ──────────────────────────────────────────────────────────────
// A project is not stored anywhere: it is the "<project>__" prefix a client puts
// on every index name (cmd/raglit/namespace.go), and /api/projects derives the
// grouping from the names. See cmd/raglit/projectsapi.go for why there is no
// projects table.

export type ProjectIndex = {
  name: string; // the daemon name — what every endpoint takes
  local: string; // what a person in that project calls it
  documents?: number;
  fragments?: number;
  pending?: number;
  running?: number;
  failed?: number;
  parent?: string; // set when this index is a branch of another
  bytes?: number; // the index on disk
  owner?: string; // set with access control on
  visibility?: "private" | "public";
  // false: listed as metadata only. The caller may not open it (another
  // owner's private index), so nothing links into it.
  readable?: boolean;
};

export type Project = {
  name: string; // "" means the indexes carrying no namespace at all
  indexes: ProjectIndex[];
  documents?: number;
  fragments?: number;
  pending?: number;
  running?: number;
  failed?: number;
  home?: string;
  watching?: boolean;
  files?: number;
};

export const listProjects = () => getJSON<{ projects: Project[] }>("/api/projects");

// What a maintained base would save a shared project (savings.go). Tokens are
// not recorded; page reads, embeddings and model time stand in for them.
export type ProjectSavings = {
  project_id: string;
  base: string;
  layers?: { name: string; documents: number; duplicates: number }[];
  duplicate_documents: number;
  duplicate_passages: number;
  duplicate_embeddings: number;
  duplicate_page_reads: number;
  duplicate_bytes: number;
  duplicate_token_input: number;
  duplicate_token_output: number;
  tokens_estimated: boolean;
  model_seconds: number;
  fanout_now: number;
  fanout_with_base: number;
  recommend: boolean;
  reason: string;
  note: string;
};
export const projectSavings = (ns: string) => getJSON<ProjectSavings>("/api/projects/savings", { ns });

export type Branch = {
  name: string;
  parent: string;
  created_at?: number;
  last_accessed_at?: number;
  documents?: number;
};

export const listBranches = () => getJSON<{ branches: Branch[] }>("/api/branches");

export const listIndexes = () => getJSON<{ indexes: IndexInfo[] }>("/indexes");
export const setIndexPaused = (index: string, paused: boolean) =>
  postJSON<{ ok: boolean }>("/api/index/pause", { index }, { paused });

// Globs refused at enqueue. `builtin` applies to every index except paths the
// index's `allow` list exempts.
export type IgnoreList = { patterns: string[]; builtin: string[]; allow: string[] };
export const getIgnore = (index: string) => getJSON<IgnoreList>("/api/index/ignore", { index });
// Replaces the lists given; an omitted list is unchanged.
export async function putIgnore(
  index: string,
  lists: { patterns?: string[]; allow?: string[] },
): Promise<IgnoreList> {
  const r = await fetch(`/api/index/ignore?${new URLSearchParams({ index }).toString()}`, {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(lists),
  });
  if (!r.ok) return fail(r);
  return (await r.json()) as IgnoreList;
}

export type PurgeResult = {
  pattern: string;
  documents: number;
  sample: string[];
  ingest_jobs: number;
  caption_jobs: number;
};
export const purgeIndex = (index: string, pattern: string, dryRun: boolean) =>
  postJSON<PurgeResult>("/api/index/purge", { index }, { pattern, dry_run: dryRun });

// The owner hint: prose a person writes about the corpus, threaded into page
// transcription, segmentation and search. GET returns the stored text; PUT
// records (or, empty, clears) it.
export const getIndexHint = (index: string) =>
  getJSON<{ hint: string }>("/api/index-hint", { index });

export async function putIndexHint(index: string, hint: string): Promise<{ hint: string }> {
  const r = await fetch(`/api/index-hint?${new URLSearchParams({ index }).toString()}`, {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ hint }),
  });
  if (!r.ok) return fail(r);
  return (await r.json()) as { hint: string };
}

export const getStatus = (index: string) => getJSON<StatusSnapshot>("/status", { index });

export const listJobs = (index: string, limit = 200) =>
  getJSON<{ jobs: Job[] }>("/api/jobs", { index, limit });

// Bulk job controls: act on a whole state, not one id. Both answer
// { ok, count } with how many rows moved; a count of 0 is a success —
// nothing was in that state. Ingest jobs only: identity rows keep their
// per-row retry/cancel, which live on /api/identify/queue.
export const bulkRetryJobs = (index: string) =>
  postJSON<{ ok: boolean; count: number }>("/api/jobs/bulk-retry", { index });

export const bulkDeleteJobs = (index: string) =>
  postJSON<{ ok: boolean; count: number }>("/api/jobs/bulk-delete", { index });

// One row of the merged activity feed: an ingest_jobs row or an identity_jobs
// row, newest first by enqueued_at. Kind names the queue (and, for identity,
// the mode): ingest | caption | tags | extract.
export type ActivityItem = {
  id: number;
  kind: "ingest" | "caption" | "tags" | "extract";
  state: string;
  error?: string;
  enqueued_at: number;
  started_at?: number;
  finished_at?: number;
  // Ingest rows.
  url?: string;
  title?: string;
  lane?: string;
  fragments?: number;
  // Identity rows. mode is the ask as stored (identity|tags|fields).
  path?: string;
  mode?: string;
  force?: boolean;
};

// The merged feed: both job tables as one ordered timeline (raglit.Store.
// Activity), so an index working through captions does not look idle next to
// its ingest queue. kind and state filter server-side and compose.
export const listActivity = (
  index: string,
  kind?: string,
  state?: string,
  limit = 100,
) =>
  getJSON<{ items: ActivityItem[] }>("/api/activity", {
    index,
    kind,
    state,
    limit,
  });

// One job by id, however old. listJobs answers "the newest N", which is the
// wrong shape for a citation: the health report links AT job 927 while the
// newest is 1467, so the row the link is about is not in the window at all.
export const getJob = (index: string, id: number) =>
  getJSON<{ jobs: Job[] }>("/api/jobs", { index, id }).then((r) => r.jobs?.[0]);

export const listDocuments = (index: string) =>
  getJSON<{ root?: string; documents: DocumentRow[] }>("/api/documents", { index });

// `searched` is every index the daemon actually read — after wildcards, access
// and sibling branches — so "N results from M indexes" counts what was searched,
// not only the indexes that happened to have hits. `skipped` sat out a search by
// meaning because they have no embedding model. `facets` is the per-facet-value
// count over the FULL matching set (server-side, not the truncated page), so a
// UI rail shows a number the page limit cannot under-count.
export type Facet = { key: string; value: string; count: number };
// One facet value selected in the UI rail; the params are the query params the
// daemon binds (fkind, frole, fcontent, ftype, forigin). Absent keys are not
// sent: qs() skips undefined. The server narrows the hits and recomputes the
// other facets' counts under the active filter.
export type FacetFilter = {
  fkind?: string;
  frole?: string;
  fcontent?: string;
  ftype?: string;
  forigin?: string;
};
export type SearchResult = { hits: Hit[]; searched?: string[]; skipped?: string[]; facets?: Facet[] };
export const search = (index: string, q: string, mode: string, f?: FacetFilter) =>
  getJSON<SearchResult>("/search", { index, q, mode, ...f });

// One document, assembled server-side. cmd/raglit/docdetail.go explains why the
// join happens there and not here: a UI stitching five responses together gets
// to decide what "reviewed" means, and that decision belongs next to the data.
export type DocIdentity = {
  name?: string;
  summary?: string;
  kind?: string;
  source?: string; // "machine" | "person"
  model?: string;
  at?: string;
};

export type DocFigure = {
  kind?: string;
  description: string;
};

export type DocPage = {
  page: number;
  text: string;
  source?: string;
  engine?: string;
  read_by?: string;
  read_at?: string;
  image_url?: string;
  has_layout?: boolean;
  figures?: DocFigure[];
};

// One block the layout-aware reader reported: where it is, what kind it thought
// it was, and what it read there. Coordinates are normalised 0-1000 PER AXIS,
// independently — not pixels — so they place as percentages with no image
// dimensions and stay aligned at any rendered width.
export type LayoutBox = {
  x0: number;
  y0: number;
  x1: number;
  y1: number;
  label?: string;
  text?: string;
};

// A page seen three ways: what the reader saw (boxes), what it wrote (raw), and
// what search actually matches (indexed). They have differed by 40% of their
// bytes with nothing to show it.
export type PageLayout = {
  doc: string;
  page: number;
  engine?: string;
  model?: string;
  has_image: boolean;
  img_w?: number;
  img_h?: number;
  boxes?: LayoutBox[];
  raw?: string;
  indexed?: string;
};

export function getPageLayout(index: string, path: string, page: number) {
  return getJSON<PageLayout>("/api/page-layout", { index, path, page });
}

export type DocJob = {
  id: number;
  state: string; // pending | running
  mode?: string;
  since?: number;
};

export type SeenInRow = {
  path: string; // display path (root-relative), accepted by every document endpoint
  title?: string;
  jaccard?: number;
  relation?: string;
  ruling?: string;
};

export type HistoryEvent = {
  // ingest | reading | verdict. An ingest row's `seq` is its job id, `source`
  // the job's state (done | error), and `note` where it was read from.
  kind: string;
  page?: number;
  seq?: number;
  source?: string;
  note?: string;
  by?: string;
  at?: string;
  active?: boolean;
  unit?: string;
  text?: string;
};

export type AttestSummary = {
  producer?: string;
  total?: number;
  confirmed?: number;
  corrected?: number;
  affirmed?: number;
  unclear?: number;
  untouched?: number;
};

// A part of a document: a region id, a page number, or an attest unit id.
// At most one field is set; none is a whole-document ruling.
export type DocLocator = {
  region?: string;
  page?: number;
  unit?: string;
};

// One recorded directional ruling (corrected-by or invalidated-by) that
// involves the document. `doc_is_a` is true when THIS document is the
// corrected/invalidated side: "it is corrected by B". When false, this
// document is B: "it corrects A". The store keeps the direction as recorded —
// a corrected document is never hidden, and a chain comes back as every link
// with its own direction, not one collapsed winner.
export type DirectionalRelation = {
  a: string;
  b: string;
  kind: "corrected-by" | "invalidated-by";
  doc_is_a: boolean;
  locator?: DocLocator;
  note?: string;
  by?: string;
  at?: string;
};

export type DocDetail = {
  // Display path, relative to `root` (or "@…" for raglit's storage).
  path: string;
  // The handle the attest mount takes: ROOT-RELATIVE, because Root is attest's
  // security boundary. Usually equal to `path`; EMPTY for a document in
  // raglit's own storage ("@…"), which is outside the review mount.
  asset?: string;
  // The index root `path` is relative to.
  root?: string;
  title: string;
  kind?: string;
  identity?: DocIdentity;
  original?: string;
  // When it first came into the index, RFC 3339.
  added_at?: string;
  pages?: DocPage[];
  text?: string;
  seen_in?: SeenInRow[];
  attest?: AttestSummary;
  history?: HistoryEvent[];
  // Work already queued for this document. It gates the re-ingest/re-read
  // buttons: the queue does not dedupe, so a button that stays live while a job
  // runs is an invitation to start the same minutes-long VLM pass three times.
  in_flight?: DocJob[];
  // Corrected-by and invalidated-by rulings involving this document, each with
  // its direction. Rendered at the top of the document, before its text.
  directional_relations?: DirectionalRelation[];
};

export const docDetail = (index: string, path: string) =>
  getJSON<DocDetail>("/api/doc-detail", { index, path });

// Re-title. There is no separate endpoint for it: /api/identify already records
// a PERSON's name/summary/kind, and identity.go guarantees a machine re-run will
// not overwrite what a person said. That guarantee is the whole feature — the
// case this exists for is an auto-title that described a survey when the
// document is somebody's annotation OF the survey.
export const identify = (
  index: string,
  path: string,
  want: { name?: string; summary?: string; kind?: string },
) => postJSON<DocIdentity>("/api/identify", { index, path, ...want });

export type Note = {
  id: number;
  page?: number | null;
  body: string;
  author?: string;
  created_at?: string;
};

export const listNotes = (index: string, path: string) =>
  getJSON<{ notes: Note[] }>("/api/notes", { index, path });

export const addNote = (
  index: string,
  path: string,
  note: { body: string; author?: string; page?: number | null },
) => postJSON<Note>("/api/notes", { index, path }, note);

export const deleteNote = (index: string, id: number) =>
  postJSON<void>("/api/notes/delete", { index, id });

// ---------------------------------------------------------------------------
// Schemaed documents, and the OTHER queue.
//
// The daemon has served all of this for a while and the UI read none of it —
// see docs/design/ui-redesign.md §1, which measured the UI reading 20 of 41 endpoints.

// A registered document type: what a form of this corpus looks like, and how to
// read one. Which fields a work order has is a property of the CORPUS, so this
// vocabulary is per-index and authored, never raglit's.
export type DocTypeInfo = {
  name: string;
  description?: string;
  // The extraction instruction. It travels with the schema because a schema
  // alone produces a confidently filled-in form.
  prompt?: string;
  schema?: unknown;
  // The documents the schema was proposed from, kept so a revision can be judged
  // against the same examples rather than whatever is at hand.
  gold?: string[];
  model?: string;
  created_at?: number;
  updated_at?: number;
};

// Extraction coverage per type. `stale` is counted APART from `extracted` on
// purpose: "88 of 88 extracted" over a schema edited yesterday is a coverage
// report that lies.
export type FieldsCoverage = {
  type: string;
  resolved: number;
  extracted: number;
  stale?: number;
};

export const listDocTypes = (index: string) =>
  getJSON<{
    types: DocTypeInfo[];
    coverage?: FieldsCoverage[];
    // The unresolved-type backlog: documents captioned by the machine that
    // carry no registered doc_type, as one total — distinct from the per-type
    // resolved counts in `coverage`.
    unresolved_type_backlog?: number;
  }>("/api/doc-types", { index });

// Whole-corpus coverage (cmd/raglit/coverageapi.go, raglit.CorpusCoverage): how
// many documents carry each of the five marks, out of total. The dashboard's
// coverage band is built from this; a daemon older than the bundle answers 404,
// which the band must say rather than render as an index with no coverage.
export type Coverage = {
  total: number;
  captioned: number;
  tagged: number;
  typed: number;
  extracted: number;
  attested: number;
};

export const getCoverage = (index: string) =>
  getJSON<{ coverage: Coverage }>("/api/coverage", { index }).then((r) => r.coverage);

// One document's record: the type's schema, filled out. `source` is "person"
// when somebody ruled on it, and a person's is never regenerated over.
export type DocFields = {
  type?: string;
  fields?: Record<string, unknown>;
  source?: string;
  by?: string;
  model?: string;
  at?: number;
  type_hash?: string;
  text_hash?: string;
};

export const getFields = (index: string, path: string) =>
  getJSON<DocFields & { index: string; path: string }>("/api/fields", { index, path });

// The identity queue — captioning, tags and extraction. A DIFFERENT table from
// ingest_jobs, which is why an index can be busy captioning while the jobs view
// shows nothing outstanding. Modes: identity | tags | fields.
export type IdentityJob = {
  id: number;
  path: string;
  state: string; // pending|running|done|skipped|error
  force?: boolean;
  mode?: string;
  error?: string;
  enqueued_at?: number;
  started_at?: number;
  finished_at?: number;
};

// `skipped` is documents there was nothing to caption for — a scanned page with
// forty characters on it. Its own state rather than a failure: nothing went
// wrong and nothing will go better next time.
export type IdentityQueueStatus = {
  pending: number;
  running: number;
  done: number;
  skipped: number;
  failed: number;
};

export const listIdentityJobs = (index: string, state?: string, limit = 100) =>
  getJSON<{ queue: IdentityQueueStatus; jobs: IdentityJob[] }>("/api/identity-jobs", {
    index,
    state,
    limit,
  });

// ── model settings (cmd/raglit/settings.go) ───────────────────────────────

export type ModelRole = "vision" | "embed" | "segment" | "identity" | "audio";

export type ProviderView = { name: string; kind: string; base_url: string; has_key: boolean };
export type RoleView = { provider: string; model: string };
export type ProviderPreset = { kind: string; label: string; base_url: string; key_hint: "required" | "optional" };

export type ModelSettings = {
  providers?: ProviderView[] | null;
  roles: Record<ModelRole, RoleView>;
  presets: ProviderPreset[];
  tesseract: boolean;
};

export type ProviderIn = {
  name: string;
  kind: string;
  base_url: string;
  api_key?: string;
  clear_key?: boolean;
};

export type ProviderModel = { id: string; vision: boolean; embed: boolean; audio: boolean; state?: string };
export type ProviderModels = { models?: ProviderModel[] | null; capabilities: boolean; error?: string };

export function getModelSettings() {
  return getJSON<ModelSettings>("/api/settings/models");
}

export async function saveModelSettings(body: { providers: ProviderIn[]; roles: Record<ModelRole, RoleView> }) {
  const r = await fetch("/api/settings/models", {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
  if (!r.ok) return fail(r);
  return (await r.json()) as { saved: boolean; reload: string };
}

// A saved provider is listed by name (its stored key is used); an unsaved or
// edited one by its URL and the key typed into the form.
export function listProviderModels(q: { provider?: string; base_url?: string; api_key?: string }) {
  return postJSON<ProviderModels>("/api/settings/models/list", undefined, q);
}

export function reembedImpact(embedModel: string) {
  return getJSON<{ indexes: number; fragments: number }>("/api/settings/models/reembed-impact", {
    embed_model: embedModel,
  });
}

// ── doc relations & slices (cmd/raglit/docrelations.go) ──────────────────

export type DocRelation = {
  a: string;
  b: string;
  kind: string;
  supersedes?: string;
  note?: string;
  by?: string;
  at?: string;
  relation?: string;
  coverage?: number;
};

export type DocSlice = {
  id: string;
  parent: string;
  from: number;
  to: number;
  title?: string;
  note?: string;
  by?: string;
  at?: string;
};

export const fetchDocRelations = (index: string, path: string) =>
  getJSON<{ relations: DocRelation[]; slices: DocSlice[] }>("/api/doc-relations", {
    index,
    path,
  });
