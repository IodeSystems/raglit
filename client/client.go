// Package client is raglit's Go client: how another program asks raglit about
// raglit's data.
//
// It exists because the alternative was tried and failed. kgraph read
// relations.jsonl directly, raglit later moved rulings into a database projected
// from an audit trail, and kgraph went on reading a file nobody wrote any more —
// no error, no warning, just stale answers. Parsing another tool's storage makes
// every storage change a silent break in a program you did not edit.
//
// So the contract is the HTTP API and never the files. raglit may reorganise its
// storage whenever it likes; a consumer only has to keep speaking this.
//
// Availability is not an error. A consumer asking about rulings on a machine
// where raglit is not running should be told "unknown", not fail: kgraph must
// still scan a corpus when no daemon is up. Every call here returns
// ErrUnavailable for that case so the caller can tell "nothing ruled" from
// "could not ask" — a distinction that matters, because the first is a fact
// about the corpus and the second is a fact about this machine.
package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ErrUnavailable means raglit could not be reached — NOT that it had nothing to
// say. Callers must not read it as an empty result.
var ErrUnavailable = errors.New("raglit is not reachable")

// DefaultAddr is the shared per-user daemon.
const DefaultAddr = "http://127.0.0.1:7420"

// Client talks to a raglit daemon.
type Client struct {
	BaseURL string
	HTTP    *http.Client
}

// New returns a client for base, defaulting to $RAGLIT_DAEMON then the shared
// per-user daemon. Discovery also consults the daemon's own state file, so a
// daemon on a non-default port is found instead of a dead default being probed.
func New(base string) *Client {
	if base == "" {
		base = os.Getenv("RAGLIT_DAEMON")
	}
	if base == "" {
		base = discover()
	}
	c := &Client{
		BaseURL: strings.TrimRight(base, "/"),
		// Short: a consumer enriching a scan must not hang on a wedged daemon.
		// Being told "unknown" quickly beats being right slowly here.
		HTTP: &http.Client{Timeout: 5 * time.Second},
	}
	// The daemon is never open: a bearer token always goes with requests to
	// it; see auth.go.
	src := EnvTokenSource("")
	if src == nil {
		src = LocalAdminTokenSource()
	}
	host := ""
	if u, err := url.Parse(c.BaseURL); err == nil {
		host = u.Host
	}
	c.HTTP.Transport = &Transport{Src: src, Allow: func(h string) bool { return h == host }}
	return c
}

// discover reads <root>/daemon.json, which the daemon writes on startup, and
// falls back to the default address.
func discover() string {
	root := os.Getenv("RAGLIT_ROOT")
	if root == "" {
		if home, err := os.UserHomeDir(); err == nil {
			root = filepath.Join(home, ".raglit")
		}
	}
	if root == "" {
		return DefaultAddr
	}
	b, err := os.ReadFile(filepath.Join(root, "daemon.json"))
	if err != nil {
		return DefaultAddr
	}
	var st struct {
		Addr string `json:"addr"`
	}
	if json.Unmarshal(b, &st) != nil || st.Addr == "" {
		return DefaultAddr
	}
	return "http://" + st.Addr
}

// Relation is a ruling on a pair of documents.
type Relation struct {
	A          string  `json:"a"`
	B          string  `json:"b"`
	Kind       string  `json:"kind"` // copy | version | unrelated
	Supersedes string  `json:"supersedes,omitempty"`
	Note       string  `json:"note,omitempty"`
	By         string  `json:"by,omitempty"`
	At         string  `json:"at,omitempty"`
	Relation   string  `json:"relation,omitempty"`
	Coverage   float64 `json:"coverage,omitempty"`
}

// Other returns the side of the pair that is not doc.
func (r Relation) Other(doc string) (string, bool) {
	switch doc {
	case r.A:
		return r.B, true
	case r.B:
		return r.A, true
	}
	return "", false
}

// Slice is a declared sub-document: a page range of a bundle.
type Slice struct {
	ID     string `json:"id"`
	Parent string `json:"parent"`
	From   int    `json:"from"`
	To     int    `json:"to"`
	Title  string `json:"title,omitempty"`
	Note   string `json:"note,omitempty"`
	By     string `json:"by,omitempty"`
	At     string `json:"at,omitempty"`
}

// Hit is one search result: a fragment of a document raglit holds.
//
// Doc is raglit's own document id, which is an ABSOLUTE path — a consumer whose
// own document paths are relative has to relativize it, and comparing the two
// unnormalized matches nothing while looking exactly like "found nothing".
type Hit struct {
	Index   string  `json:"index"`
	Doc     string  `json:"doc_id"`
	Title   string  `json:"title,omitempty"`
	Page    int     `json:"page,omitempty"`
	Score   float64 `json:"score"`
	Snippet string  `json:"snippet,omitempty"`
	// Caveat is the one line to show beside the snippet when it cannot be read
	// as the record — a model's description of an image, or a read nobody
	// measured. EMPTY for an ordinary transcription, because a caveat on every
	// row is a caveat on none.
	//
	// A consumer that shows the snippet and drops this is showing a model's
	// account of a picture as though somebody wrote it down.
	Caveat string `json:"caveat,omitempty"`
	// Trust is the same fact structured: what produced the text, whether a
	// person has ruled on it, and the per-facet confidences. Nil when raglit
	// recorded nothing about how the document was read — which is NOT a claim
	// that it is reliable, and is why Caveat is non-empty in that case.
	Trust *HitTrust `json:"trust,omitempty"`
	// Origin is the fragment's origin: empty for the document's own text,
	// "question" for a generated question. A question hit ranks with the
	// document's own text but is machine-written, not the document's words.
	Origin string `json:"origin,omitempty"`
	// Refs are the cited source passages for a "question" hit: all of them,
	// with quotes. Nil for every other hit.
	Refs []QuestionRef `json:"refs,omitempty"`
}

// QuestionRef is one reference from a generated question to the document
// fragment that answers it: page/ord locate the fragment, and Quote
// (optional) is a short span quoted from it so a person can check the
// reference against the page.
//
// Mirrored here rather than imported from raglit's root package, for the
// reason this package exists: the contract is the JSON.
type QuestionRef struct {
	Page  int    `json:"page"`
	Ord   int    `json:"ord"`
	Quote string `json:"quote,omitempty"`
}

// HitTrust is how far a hit's text can be relied on, and about WHAT.
//
// Mirrored here rather than imported from raglit's root package, for the reason
// this package exists: the contract is the JSON, so raglit may reshape its
// internals and a consumer only has to keep speaking this.
type HitTrust struct {
	// Method is what produced the text: text-layer, vision-ocr, oidio-asr, pandoc…
	Method string `json:"method,omitempty"`
	// Level is machine, adapted or attested — whether a person has been through it.
	Level string `json:"level,omitempty"`
	// DescribedPct is how much of the document a model DESCRIBED rather than
	// transcribed. -1 means it was never measured, which is distinct from 0.
	DescribedPct int `json:"described_pct,omitempty"`
	// Facets is the per-facet confidence, 0-100: text, speaker, layout, subject.
	// A facet that is ABSENT is not claimed, rather than distrusted.
	Facets map[string]int `json:"facets,omitempty"`
	// Summary renders Facets weakest-first for a reader ("subject 80%", "text 90%").
	Summary []string `json:"summary,omitempty"`
	// RuledBy is the person who ruled, when one has.
	RuledBy string `json:"ruled_by,omitempty"`
}

// DocSummary is one document as the INDEX holds it: what it is, and how much of
// it was actually read.
//
// Fragments is the number that answers "does this have readable text". A row
// with zero is IN the index and was never read — a scan nobody OCR'd, an image
// nobody captioned — and that is a different state from a document the index has
// never heard of, which is a different state again from one on disk with a text
// layer. Collapsing any two of them produces a backlog that asks somebody to
// classify a document nothing can read.
type DocSummary struct {
	Index string `json:"index"`
	Path  string `json:"path"`
	Title string `json:"title,omitempty"`
	// Fragments is the indexed text: zero means nothing readable came out of it.
	Fragments int `json:"fragments"`
	// Pages is the page COUNT, not the pages. A document may have pages and no
	// fragments, which is exactly the un-OCR'd scan.
	Pages int `json:"pages"`
	// Vision counts what was read by a vision model rather than a text layer.
	Vision   int    `json:"vision"`
	FragMode string `json:"frag_mode,omitempty"`
}

// Documents lists what an index holds. Path is raglit's absolute doc id.
//
// One call instead of one per document: a consumer asking "does this have
// readable text" for a whole corpus was otherwise a round trip per file, which
// turns a backlog listing into a network storm.
//
// IT DECODED INTO THE WRONG TYPE AND THEREFORE ALWAYS FAILED. This returned
// []Doc, whose `pages` is a LIST of pages with their text; the endpoint sends
// `pages` as a COUNT. Every real response failed to unmarshal — "cannot
// unmarshal number into Go struct field Doc.documents.pages" — so this function
// had never once returned a document.
//
// The consequence was silent and lived one layer up: kgraph's `docsWithText`
// maps an error to nil, meaning "could not ask", and its caller falls back to
// looking for a sidecar on disk. So the backlog was permanently answering the
// question the index was supposed to have answered, for every corpus, and the
// fallback made it look like it was working.
func (c *Client) Documents(ctx context.Context, index string) ([]DocSummary, error) {
	v := url.Values{}
	if index != "" {
		v.Set("index", index)
	}
	var out struct {
		Documents []DocSummary `json:"documents"`
	}
	if err := c.get(ctx, "/api/find-documents", v, &out); err != nil {
		return nil, err
	}
	return out.Documents, nil
}

// Page is one page of a document, as raglit read it.
// DocQueryMatch is one matching fragment from a query-within-document read.
type DocQueryMatch struct {
	Page int    `json:"page"`
	Text string `json:"text"`
}

type Page struct {
	Page int    `json:"page"`
	Text string `json:"text"`
}

// Doc is a document's text as raglit holds it, per page and whole.
type Doc struct {
	Index string `json:"index"`
	Path  string `json:"path"`
	Title string `json:"title,omitempty"`
	Pages []Page `json:"pages,omitempty"`
	Text  string `json:"text,omitempty"`
	// Truncated reports that Text is not the whole document. A consumer checking
	// whether a quotation appears MUST NOT read a miss as absence when this is
	// set: the passage may be in the part that was cut.
	Truncated bool `json:"truncated,omitempty"`
	// Match is populated only when a query-within-document was given: the
	// fragments matching the query, in document order. Nil when no query.
	Match []DocQueryMatch `json:"match,omitempty"`
}

// DocumentOpts is Document with offset and query-within-document parameters.
// offset is a character offset into the joined text, bounded by maxChars (0 = no cap).
// query is a case-insensitive substring; when non-empty, only matching fragments
// are returned in document order and Text is their concatenation.
// Zero-value opts (offset 0, empty query) returns exactly what Document returns.
func (c *Client) DocumentOpts(ctx context.Context, index, path string, offset int, query string) (Doc, error) {
	var out Doc
	if strings.TrimSpace(path) == "" {
		return out, nil
	}
	v := url.Values{"path": {path}}
	if index != "" {
		v.Set("index", index)
	}
	if offset > 0 {
		v.Set("offset", strconv.Itoa(offset))
	}
	if query != "" {
		v.Set("query", query)
	}
	if err := c.get(ctx, "/api/get-document", v, &out); err != nil {
		return Doc{}, err
	}
	return out, nil
}

// Document returns one document's text, per page where raglit knows the pages.
//
// PAGES, not fragments. A fragment may span a page boundary and carries a single
// page number, so a hit inside one cannot be resolved to the page it is on — a
// page number right for the start of a fragment and wrong for the rest is worse
// than none, because a reader turns confidently to the wrong page. This returns
// the per-page text raglit produced at ingest.
//
// An unreachable daemon is an error, for the reason on Search.
func (c *Client) Document(ctx context.Context, index, path string) (Doc, error) {
	var out Doc
	if strings.TrimSpace(path) == "" {
		return out, nil
	}
	v := url.Values{"path": {path}}
	if index != "" {
		v.Set("index", index)
	}
	if err := c.get(ctx, "/api/get-document", v, &out); err != nil {
		return Doc{}, err
	}
	return out, nil
}

// Search runs one query against a named index and returns the best n fragments.
//
// index is raglit's full index name, which for a project-scoped index is
// "<project>__<index>" — the daemon namespaces them, and passing a bare project
// name silently searches somebody else's corpus.
//
// An unreachable daemon is an ERROR, never an empty result. A consumer deciding
// whether a corpus holds a document cannot be handed "no" when the truth is "not
// asked": that is the one answer that stops a person looking for evidence that
// is actually there.
func (c *Client) Search(ctx context.Context, index, q string, n int) ([]Hit, error) {
	if strings.TrimSpace(q) == "" {
		return nil, nil
	}
	if n <= 0 {
		n = 10
	}
	v := url.Values{"q": {q}, "n": {strconv.Itoa(n)}}
	if index != "" {
		v.Set("index", index)
	}
	var out struct {
		Hits []Hit `json:"hits"`
	}
	if err := c.get(ctx, "/search", v, &out); err != nil {
		return nil, err
	}
	return out.Hits, nil
}

// Alive reports whether the daemon answers.
func (c *Client) Alive(ctx context.Context) bool {
	var out struct {
		Status string `json:"status"`
	}
	return c.get(ctx, "/api/health", nil, &out) == nil
}

// Relations returns every ruling for a project. doc, when non-empty, narrows to
// rulings involving that document.
func (c *Client) Relations(ctx context.Context, project, doc string) ([]Relation, error) {
	q := url.Values{"project": {project}}
	if doc != "" {
		q.Set("doc", doc)
	}
	var out struct {
		Relations []Relation `json:"relations"`
	}
	if err := c.get(ctx, "/api/relations", q, &out); err != nil {
		return nil, err
	}
	return out.Relations, nil
}

// Slices returns declared sub-documents for a project, optionally one bundle's.
func (c *Client) Slices(ctx context.Context, project, parent string) ([]Slice, error) {
	q := url.Values{"project": {project}}
	if parent != "" {
		q.Set("parent", parent)
	}
	var out struct {
		Slices []Slice `json:"slices"`
	}
	if err := c.get(ctx, "/api/slices", q, &out); err != nil {
		return nil, err
	}
	return out.Slices, nil
}

func (c *Client) get(ctx context.Context, path string, q url.Values, into any) error {
	u := c.BaseURL + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		// Connection refused, DNS, timeout: the daemon is not there. Wrapped so a
		// caller can distinguish it from a daemon that answered with an error.
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		// An older daemon without these routes. Same meaning as unreachable: this
		// raglit cannot answer, so the caller must say "unknown" rather than
		// "none" — silently reporting no rulings is the failure this whole
		// package exists to prevent.
		return fmt.Errorf("%w: daemon has no %s (older raglit?)", ErrUnavailable, path)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("raglit %s: %s", path, resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(into)
}

// Withdrawal is a document ruled OUT of the corpus, with the grounds recorded.
//
// Withdrawing and deleting are different acts, and the difference is the whole
// point of reading this: a delete removes rows and the next sweep puts the
// document back, so it is a preference. A withdrawal is a RULING — it carries
// grounds, it is recorded where git can blame it, and the ingest path honours
// it. A consumer that walks the directory instead of asking will offer a
// withdrawn document as a candidate forever, identically on every run, and
// nothing anywhere will say it was ruled out.
//
// Only Path and Reason: the report this reads is keyed on the ruling, and who
// ruled and when are not on it. Ask the judgement store if you need them.
type Withdrawal struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// Withdrawals lists what has been ruled out of an index, path order.
//
// Read off the health report rather than a ledger endpoint of its own, because
// that report is already where a withdrawal is published — `kind=withdrawn` IS
// the list, and it is exempted there from the filter that hides withdrawn
// documents from every other kind.
//
// AN UNREACHABLE DAEMON IS AN ERROR, and a caller must not read it as "nothing
// has been withdrawn". Those are the two answers this exists to keep apart: one
// says a ruling was made, the other says nobody could ask. `get` returns
// ErrUnavailable for both a stopped daemon and one too old to have the route.
func (c *Client) Withdrawals(ctx context.Context, index string) ([]Withdrawal, error) {
	v := url.Values{"kind": {"withdrawn"}}
	if index != "" {
		v.Set("index", index)
	}
	var out struct {
		Problems []struct {
			Subject string `json:"subject"`
			Detail  string `json:"detail"`
		} `json:"problems"`
	}
	if err := c.get(ctx, "/api/problems", v, &out); err != nil {
		return nil, err
	}
	ws := make([]Withdrawal, 0, len(out.Problems))
	for _, p := range out.Problems {
		ws = append(ws, Withdrawal{Path: p.Subject, Reason: p.Detail})
	}
	return ws, nil
}
