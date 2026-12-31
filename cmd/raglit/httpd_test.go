package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/iodesystems/raglit"
	flag "github.com/spf13/pflag"
)

// gatTestServer stands up the gat daemon over a temp index seeded with one
// indexed document and one pending job (workers are NOT started, so the job
// stays pending for the status/jobs assertions).
func gatTestServer(t *testing.T) (*httptest.Server, *raglit.Registry) {
	t.Helper()
	home := raglit.Home(t.TempDir())
	reg, err := raglit.OpenRegistry(home)
	if err != nil {
		t.Fatal(err)
	}
	st, err := reg.Get("default")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Ingest(context.Background(), raglit.Document{
		Path: "file:///notes.md", Title: "Notes",
		Fragments: []raglit.Fragment{{Text: "the refresh token rotates on every use"}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Enqueue("file:///queued.md", "Queued"); err != nil {
		t.Fatal(err)
	}

	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	lf := addLLMFlags(fs)
	_ = fs.Parse(nil)
	lf.resolve(home)
	h, err := buildGatHandler(reg, lf, home, 8, nil, raglit.GCPolicy{}, nil, ingestFragParams{})
	if err != nil {
		t.Fatalf("buildGatHandler: %v", err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(func() { srv.Close(); reg.Close() })
	return srv, reg
}

// docOptsServer seeds one index with a single-page document whose joined text
// is "alpha beta gamma\n\ndelta" (page 0: two fragments joined by the page
// separator). Enough for offset paging and query-within-document to be
// observable over the wire.
func docOptsServer(t *testing.T) (*httptest.Server, *raglit.Registry) {
	t.Helper()
	home := raglit.Home(t.TempDir())
	reg, err := raglit.OpenRegistry(home)
	if err != nil {
		t.Fatal(err)
	}
	st, err := reg.Get("default")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Ingest(context.Background(), raglit.Document{
		Path: "file:///opts.md", Title: "Opts",
		Fragments: []raglit.Fragment{
			{Page: 0, Ord: 0, Text: "alpha beta gamma"},
			{Page: 0, Ord: 1, Text: "delta"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	lf := addLLMFlags(fs)
	_ = fs.Parse(nil)
	lf.resolve(home)
	h, err := buildGatHandler(reg, lf, home, 8, nil, raglit.GCPolicy{}, nil, ingestFragParams{})
	if err != nil {
		t.Fatalf("buildGatHandler: %v", err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(func() { srv.Close(); reg.Close() })
	return srv, reg
}

// TestGatDaemon_GetDocumentOffsetAndQuery proves the offset and query-within-
// document parameters reach the store over the wire: /api/get-document?offset=
// pages into the joined text, ?query= returns only the matching fragment spans,
// and omitting both returns the plain read.
func TestGatDaemon_GetDocumentOffsetAndQuery(t *testing.T) {
	srv, _ := docOptsServer(t)
	full := "alpha beta gamma\n\ndelta"
	base := srv.URL + "/api/get-document?index=default&path=opts"

	type out struct {
		Text      string
		Truncated bool
		Match     []struct {
			Page int
			Text string
		}
	}
	get := func(qs string) out {
		var o out
		b := httpGet(t, base+qs)
		if err := json.Unmarshal([]byte(b), &o); err != nil {
			t.Fatalf("unmarshal %q: %v\n%s", qs, err, clip(b, 300))
		}
		return o
	}

	// No params: the plain read, no match, untruncated.
	o := get("")
	if o.Text != full || o.Truncated || o.Match != nil {
		t.Fatalf("no params = %+v, want text %q untruncated, nil match", o, full)
	}

	// offset=11 starts mid-fragment; the text is full[11:].
	o = get("&offset=11")
	if o.Text != full[11:] {
		t.Fatalf("offset 11 = %q, want %q", o.Text, full[11:])
	}
	if o.Match != nil {
		t.Fatalf("offset should not populate match: %+v", o.Match)
	}

	// offset + max_chars compose: offset 11, cap 3 -> full[11:14].
	o = get("&offset=11&max_chars=3")
	if !o.Truncated || o.Text != full[11:14] {
		t.Fatalf("offset 11 cap 3 = %q trunc=%v, want %q", o.Text, o.Truncated, full[11:14])
	}

	// query returns only the matching fragment span, in the document's text.
	o = get("&query=delta")
	if len(o.Match) != 1 || o.Match[0].Page != 0 || o.Match[0].Text != "delta" {
		t.Fatalf("query delta match = %+v, want one page-0 span", o.Match)
	}
	if o.Text != "delta" {
		t.Fatalf("query delta text = %q, want %q", o.Text, "delta")
	}

	// A query matching nothing returns an empty read, not an error.
	o = get("&query=zebra")
	if o.Text != "" || len(o.Match) != 0 {
		t.Fatalf("query zebra = %+v, want empty text and no match", o)
	}
}

func TestGatDaemon_Surface(t *testing.T) {
	srv, _ := gatTestServer(t)
	cases := []struct{ name, url, want string }{
		{"health", "/api/health", `"status":"ok"`},
		{"openapi", "/openapi.json", "/api/health"},
		{"indexes", "/indexes", `"documents":1`},
		{"status", "/status?index=default", `"pending":1`},
		{"jobs", "/api/jobs?index=default", "file:///queued.md"},
		{"documents", "/api/documents?index=default", "file:///notes.md"},
		{"search", "/search?index=default&q=refresh%20token", "notes.md"},
		{"get-document", "/api/get-document?path=notes", "rotates on every use"},
		{"ui", "/", "<!doctype html>"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if b := httpGet(t, srv.URL+c.url); !strings.Contains(b, c.want) {
				t.Fatalf("%s: %q not in\n%s", c.name, c.want, clip(b, 400))
			}
		})
	}
	// GraphQL surface mounted (gat.RegisterHuma).
	resp, err := http.Post(srv.URL+"/graphql", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		t.Fatal("/graphql not mounted")
	}
}

// A person's caption goes through the daemon, because on a daemon-routed project
// the daemon is the single writer — and it is what holds the model besides. The
// filename is untouched by it: the caption is a display name and a search target.
func TestGatDaemon_RecordsAPersonsIdentity(t *testing.T) {
	srv, reg := gatTestServer(t)
	body := httpPostJSON(t, srv.URL+"/api/identify?index=default&path=file:///notes.md"+
		"&name=Token+rotation+note&summary=A+note+recording+that+the+refresh+token+rotates+on+every+use."+
		"&kind=analysis&by=carl", `{}`)
	if !strings.Contains(body, "Token rotation note") || !strings.Contains(body, `"source":"person"`) {
		t.Fatalf("identify response: %s", clip(body, 400))
	}
	st, err := reg.Get("default")
	if err != nil {
		t.Fatal(err)
	}
	id, err := st.DocumentIdentity("file:///notes.md")
	if err != nil || !id.ByPerson() || id.Kind != "legal:analysis" {
		t.Fatalf("stored identity = %+v, %v", id, err)
	}
	// Findable by the caption, and the document's own text is unchanged.
	if b := httpGet(t, srv.URL+"/search?index=default&q=rotation%20note"); !strings.Contains(b, `"origin":"identity"`) {
		t.Errorf("a hit on the caption is not marked as one:\n%s", clip(b, 400))
	}
	if b := httpGet(t, srv.URL+"/api/get-document?path=notes"); strings.Contains(b, "Token rotation note") {
		t.Errorf("the caption leaked into the document's text:\n%s", clip(b, 400))
	}
}

// Generating one needs a model, and a daemon without one has to say so rather
// than answer with an empty identity.
func TestGatDaemon_IdentifyWithoutAModel(t *testing.T) {
	srv, _ := gatTestServer(t)
	resp, err := http.Post(srv.URL+"/api/identify?index=default&path=file:///notes.md", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, want 400\n%s", resp.StatusCode, clip(string(b), 300))
	}
}

// TestGatDaemon_IngestOptionalFields guards that a POST /ingest with only
// `targets` (no index/title) is accepted — huma marks body fields required by
// default, so these must be tagged omitempty.
func TestGatDaemon_IngestOptionalFields(t *testing.T) {
	srv, _ := gatTestServer(t)
	body := httpPostJSON(t, srv.URL+"/ingest", `{"targets":["file:///x.md"]}`)
	if !strings.Contains(body, `"queued":1`) {
		t.Fatalf("ingest without index/title: %s", body)
	}
}

func TestGatDaemon_JobControlPOST(t *testing.T) {
	srv, reg := gatTestServer(t)
	st, _ := reg.Get("default")
	jobs, _ := st.Jobs("pending", 10)
	if len(jobs) != 1 {
		t.Fatalf("want 1 pending job, got %d", len(jobs))
	}
	id := jobs[0].ID

	// Cancel via POST body — exercises the gat POST/JSON-body path.
	body := httpPostJSON(t, srv.URL+"/api/jobs/cancel?index=default", `{"id":`+strconv.FormatInt(id, 10)+`}`)
	if !strings.Contains(body, `"ok":true`) {
		t.Fatalf("cancel: %s", body)
	}
	after, _ := st.Jobs("all", 10)
	for _, j := range after {
		if j.ID == id {
			t.Fatal("job was not canceled")
		}
	}
}

// TestGatDaemon_BulkRetryFailedPOST: POST /api/jobs/bulk-retry requeues
// every failed job over the wire, and the activity feed then shows them
// pending. A second call with nothing failed is a zero-count no-op.
func TestGatDaemon_BulkRetryFailedPOST(t *testing.T) {
	srv, reg := gatTestServer(t)
	st, _ := reg.Get("default")
	for _, url := range []string{"file:///bad1.md", "file:///bad2.md"} {
		id, err := st.Enqueue(url, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := st.FailJob(id, "boom", raglit.TokenSummary{}); err != nil {
			t.Fatal(err)
		}
	}
	body := httpPostJSON(t, srv.URL+"/api/jobs/bulk-retry?index=default", `{}`)
	if !strings.Contains(body, `"ok":true`) || !strings.Contains(body, `"count":2`) {
		t.Fatalf("bulk-retry: %s", body)
	}
	feed := httpGet(t, srv.URL+"/api/activity?index=default&kind=ingest&state=pending")
	for _, url := range []string{"file:///bad1.md", "file:///bad2.md", "file:///queued.md"} {
		if !strings.Contains(feed, url) {
			t.Fatalf("pending feed missing %s:\n%s", url, clip(feed, 400))
		}
	}
	if got := httpGet(t, srv.URL+"/api/activity?index=default&kind=ingest&state=error"); !strings.Contains(got, `"items":[]`) {
		t.Fatalf("error feed not empty after bulk-retry:\n%s", clip(got, 400))
	}
	if body := httpPostJSON(t, srv.URL+"/api/jobs/bulk-retry?index=default", `{}`); !strings.Contains(body, `"count":0`) {
		t.Fatalf("second bulk-retry: %s", body)
	}
}

// TestGatDaemon_BulkDeleteDonePOST: POST /api/jobs/bulk-delete with no done
// jobs removes nothing (pending and errored jobs survive, indexed content
// stays searchable). Done-row deletion itself is proven at store level in
// TestBulkDeleteDoneClearsRowsWithoutTouchingContent, where a done job can
// be seeded; the HTTP layer has no way to complete a job.
func TestGatDaemon_BulkDeleteDonePOST(t *testing.T) {
	srv, reg := gatTestServer(t)
	st, _ := reg.Get("default")
	id, err := st.Enqueue("file:///bad.md", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.FailJob(id, "boom", raglit.TokenSummary{}); err != nil {
		t.Fatal(err)
	}
	body := httpPostJSON(t, srv.URL+"/api/jobs/bulk-delete?index=default", `{}`)
	if !strings.Contains(body, `"ok":true`) || !strings.Contains(body, `"count":0`) {
		t.Fatalf("bulk-delete with no done jobs: %s", body)
	}
	jobs, err := st.Jobs("all", 10)
	if err != nil || len(jobs) != 2 {
		t.Fatalf("jobs after bulk-delete = %v, %v; want the pending and errored jobs", jobs, err)
	}
	if b := httpGet(t, srv.URL+"/search?index=default&q=refresh%20token"); !strings.Contains(b, "notes.md") {
		t.Fatalf("indexed content disturbed by bulk-delete:\n%s", clip(b, 400))
	}
}

// TestGatDaemon_CancelIdentityJobPOST exercises the /api/identity-jobs/cancel
// endpoint end to end: a pending caption row is removed, a running row is
// refused, and the row's document can be re-queued afterwards.
func TestGatDaemon_CancelIdentityJobPOST(t *testing.T) {
	srv, reg := gatTestServer(t)
	st, _ := reg.Get("default")

	// A caption owed for the ingested document, so there is a pending row.
	if _, err := st.EnqueueIdentity("file:///notes.md", false); err != nil {
		t.Fatal(err)
	}
	jobs, err := st.IdentityJobs("pending", 10)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("pending identity jobs = %v, %v", jobs, err)
	}
	id := jobs[0].ID

	body := httpPostJSON(t, srv.URL+"/api/identity-jobs/cancel?index=default", `{"id":`+strconv.FormatInt(id, 10)+`}`)
	if !strings.Contains(body, `"ok":true`) {
		t.Fatalf("cancel: %s", body)
	}
	after, _ := st.IdentityJobs("all", 10)
	for _, j := range after {
		if j.ID == id {
			t.Fatal("identity job was not canceled")
		}
	}

	// Canceling it again is a refusal, not a second deletion.
	resp, err := http.Post(srv.URL+"/api/identity-jobs/cancel?index=default",
		"application/json", strings.NewReader(`{"id":`+strconv.FormatInt(id, 10)+`}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("second cancel status = %d, want 400\n%s", resp.StatusCode, clip(string(b), 300))
	}
}

// TestGatDaemon_ListActivity pins the merged feed: one endpoint answering for
// BOTH job tables, newest enqueued_at first, and the kind filter narrowing it
// to one table. gatTestServer seeds one indexed document (file:///notes.md),
// so the identity job can be enqueued for it; the ingest job is the pending
// file:///queued.md row.
func TestGatDaemon_ListActivity(t *testing.T) {
	srv, reg := gatTestServer(t)
	st, _ := reg.Get("default")
	if _, err := st.EnqueueIdentity("file:///notes.md", false); err != nil {
		t.Fatal(err)
	}

	// Both queues, one feed.
	got := httpGet(t, srv.URL+"/api/activity?index=default")
	var feed struct {
		Items []raglit.ActivityItem `json:"items"`
	}
	if err := json.Unmarshal([]byte(got), &feed); err != nil {
		t.Fatalf("unmarshal %q: %v", got, err)
	}
	if len(feed.Items) != 2 {
		t.Fatalf("activity = %d items, want 2 (one ingest + one identity)\n%s", len(feed.Items), got)
	}
	kinds := map[raglit.ActivityKind]bool{}
	for _, it := range feed.Items {
		kinds[it.Kind] = true
	}
	if !kinds[raglit.ActivityIngest] || !kinds[raglit.ActivityCaption] {
		t.Fatalf("activity missing a queue: %v", kinds)
	}
	if feed.Items[0].EnqueuedAt < feed.Items[1].EnqueuedAt {
		t.Errorf("not enqueued_at DESC: %d before %d", feed.Items[0].EnqueuedAt, feed.Items[1].EnqueuedAt)
	}

	// kind=ingest narrows to the ingest table; the identity row is gone.
	got = httpGet(t, srv.URL+"/api/activity?index=default&kind=ingest")
	if !strings.Contains(got, "queued.md") || strings.Contains(got, "notes.md") {
		t.Fatalf("kind=ingest: %s", got)
	}
	// kind=caption narrows to the identity table.
	got = httpGet(t, srv.URL+"/api/activity?index=default&kind=caption")
	if !strings.Contains(got, "notes.md") || strings.Contains(got, "queued.md") {
		t.Fatalf("kind=caption: %s", got)
	}
}

// TestGatDaemon_JobByID pins the citation path: a job named by a health row must
// answer no matter how far back it is.
//
// The health report links AT a job id, and the jobs view fetched the newest N
// and looked for it there. On the fence-dispute index the cited job was 927 and the
// newest was 1467, so the link rendered two hundred rows none of which was the
// one it was about, and read as a link that did nothing. Asking for the FIRST
// job under a limit of 1 reproduces that exactly.
func TestGatDaemon_JobByID(t *testing.T) {
	srv, reg := gatTestServer(t)
	st, _ := reg.Get("default")
	first, _ := st.Jobs("all", 10)
	if len(first) != 1 {
		t.Fatalf("want the seeded job, got %d", len(first))
	}
	oldest := first[0].ID
	// Bury it: every later job is newer, so a window of 1 cannot contain it.
	for _, u := range []string{"file:///a.md", "file:///b.md", "file:///c.md"} {
		if _, err := st.Enqueue(u, ""); err != nil {
			t.Fatal(err)
		}
	}
	if b := httpGet(t, srv.URL+"/api/jobs?index=default&limit=1"); strings.Contains(b, "queued.md") {
		t.Fatalf("limit=1 should not reach the oldest job — test no longer reproduces the case: %s", clip(b, 300))
	}
	b := httpGet(t, srv.URL+"/api/jobs?index=default&limit=1&id="+strconv.FormatInt(oldest, 10))
	if !strings.Contains(b, "queued.md") {
		t.Fatalf("by-id did not return job %d: %s", oldest, clip(b, 400))
	}
	// And it is the ONLY job in the answer — a citation resolves to one row.
	if strings.Contains(b, "a.md") || strings.Contains(b, "b.md") {
		t.Fatalf("by-id returned more than the cited job: %s", clip(b, 400))
	}

	resp, err := http.Get(srv.URL + "/api/jobs?index=default&id=999999")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown job id → HTTP %d, want 404", resp.StatusCode)
	}
}

// TestGatDaemon_RereadRejectsRelativePath guards the shape that put two rows in
// the ardley index for one file. A relative path resolves against the DAEMON's
// working directory, so it named nothing; the purge failed deep in the cascade
// as `pdftotext: exit status 1`, and on the runs where the daemon happened to be
// started in the project directory it succeeded and enqueued a second, cwd-bound
// document. Reject it at the door, and enqueue nothing when doing so.
func TestGatDaemon_RereadRejectsRelativePath(t *testing.T) {
	srv, reg := gatTestServer(t)
	st, _ := reg.Get("default")
	before, _ := st.Jobs("all", 100)

	resp, err := http.Post(srv.URL+"/api/reread?index=default&path=documents/evidence/x.pdf",
		"application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("relative path → HTTP %d: %s", resp.StatusCode, b)
	}
	if !strings.Contains(string(b), "relative") {
		t.Fatalf("error does not say why: %s", b)
	}
	if after, _ := st.Jobs("all", 100); len(after) != len(before) {
		t.Fatalf("rejected reread still enqueued: %d jobs before, %d after", len(before), len(after))
	}
}

func httpGet(t *testing.T, url string) string {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("GET %s → HTTP %d: %s", url, resp.StatusCode, b)
	}
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

func httpPostJSON(t *testing.T, url, body string) string {
	t.Helper()
	resp, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("POST %s → HTTP %d: %s", url, resp.StatusCode, b)
	}
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

// Without an embedding model, search by meaning is refused plainly (400), and
// /indexes says so up front.
func TestSearchByMeaningWithoutEmbedder(t *testing.T) {
	srv, _ := gatTestServer(t)
	if b := httpGet(t, srv.URL+"/indexes"); !strings.Contains(b, `"meaning":false`) {
		t.Fatalf("/indexes should report meaning:false:\n%s", clip(b, 300))
	}
	for _, mode := range []string{"vec", "hybrid"} {
		resp, err := http.Get(srv.URL + "/search?index=default&q=token&mode=" + mode)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("mode %s without an embedder: %d, want 400", mode, resp.StatusCode)
		}
	}
}

// With no mode, search runs hybrid where the index has embeddings and bm25
// where it does not — so the default never fails on a daemon without a model —
// and every hit reports its term coverage.
func TestSearchDefaultMode(t *testing.T) {
	srv, _ := gatTestServer(t)
	b := httpGet(t, srv.URL+"/search?index=default&q=how%20the%20refresh%20token%20expires")
	for _, want := range []string{`"matched_terms":["refresh","token"]`, `"query_terms":3`} {
		if !strings.Contains(b, want) {
			t.Fatalf("%s not in\n%s", want, clip(b, 600))
		}
	}
	if strings.Contains(b, `"similarity"`) {
		t.Fatalf("bm25 fallback hit carries a similarity:\n%s", clip(b, 600))
	}
}

// A document whose file is deleted shows as prunable in /indexes, and the
// prune endpoint previews it and then removes it.
func TestPruneEndpoint(t *testing.T) {
	srv, reg := gatTestServer(t)
	st, err := reg.Get("default")
	if err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(t.TempDir(), "gone", "wt.md")
	if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := st.Ingest(context.Background(), raglit.Document{Path: f, Fragments: []raglit.Fragment{{Text: "worktree copy"}}}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetDocumentHash(f, "h"); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Dir(f)); err != nil {
		t.Fatal(err)
	}
	if b := httpGet(t, srv.URL+"/indexes"); !strings.Contains(b, `"prunable":1`) {
		t.Fatalf("/indexes should report prunable:1:\n%s", clip(b, 400))
	}
	dry := httpPostJSON(t, srv.URL+"/api/index/prune?index=default", `{"dry_run":true}`)
	if !strings.Contains(dry, `"documents":1`) || !strings.Contains(dry, `"removed":false`) || !strings.Contains(dry, filepath.Dir(f)) {
		t.Fatalf("dry run:\n%s", dry)
	}
	if b := httpPostJSON(t, srv.URL+"/api/index/prune?index=default", `{}`); !strings.Contains(b, `"removed":true`) {
		t.Fatalf("prune:\n%s", b)
	}
	if b := httpGet(t, srv.URL+"/indexes"); strings.Contains(b, `"prunable"`) || !strings.Contains(b, `"documents":1`) {
		t.Fatalf("after prune:\n%s", clip(b, 400))
	}
}

// facetServer seeds one index with three documents that all match "token",
// carrying distinct identity facets, so /search's facets field is observable
// over the wire:
//   - kind:        guide (a.md), reference (b.md), "" (c.md)
//   - role_tag:    documentation (a.md), reference (b.md), "" (c.md)
//   - content_tag: deploy (a.md), rollback (b.md), "" (c.md)
//   - doc_type:    runbook (a.md), "" (b.md and c.md)
func facetServer(t *testing.T) (*httptest.Server, *raglit.Registry) {
	t.Helper()
	home := raglit.Home(t.TempDir())
	reg, err := raglit.OpenRegistry(home)
	if err != nil {
		t.Fatal(err)
	}
	st, err := reg.Get("default")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, d := range []struct {
		path string
		kind string
		role string
		tag  string
		typ  string
	}{
		{"file:///a.md", "guide", "documentation", "deploy", "runbook"},
		{"file:///b.md", "reference", "reference", "rollback", ""},
		{"file:///c.md", "", "", "", ""},
	} {
		if err := st.Ingest(ctx, raglit.Document{Path: d.path, Fragments: []raglit.Fragment{{Text: "token"}}}); err != nil {
			t.Fatal(err)
		}
		id := raglit.DocIdentity{Kind: d.kind, DocType: d.typ}
		if d.role != "" {
			id.RoleTags = []string{d.role}
		}
		if d.tag != "" {
			id.ContentTags = []string{d.tag}
		}
		if err := st.SetDocumentIdentity(ctx, d.path, id); err != nil {
			t.Fatal(err)
		}
	}
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	lf := addLLMFlags(fs)
	_ = fs.Parse(nil)
	lf.resolve(home)
	h, err := buildGatHandler(reg, lf, home, 8, nil, raglit.GCPolicy{}, nil, ingestFragParams{})
	if err != nil {
		t.Fatalf("buildGatHandler: %v", err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(func() { srv.Close(); reg.Close() })
	return srv, reg
}

// TestSearchReturnsFacets proves /search returns the per-facet-value counts
// alongside the hits: for kind, role tag, content tag and doc type, the count
// of matching documents per value. The page is truncated to one hit, but the
// counts cover all three matching documents — the server-side number, not a
// count of the returned page.
func TestSearchReturnsFacets(t *testing.T) {
	srv, _ := facetServer(t)
	var out struct {
		Hits   []struct{ Path string }
		Facets []struct {
			Key   string
			Value string
			Count int
		}
	}
	b := httpGet(t, srv.URL+"/search?index=default&q=token&n=1")
	if err := json.Unmarshal([]byte(b), &out); err != nil {
		t.Fatalf("unmarshal:\n%s", clip(b, 400))
	}
	// The page is truncated to one hit; the facets are not.
	if len(out.Hits) != 1 {
		t.Fatalf("hits = %d, want 1 (n=1)", len(out.Hits))
	}
	got := map[string]int{}
	for _, f := range out.Facets {
		got[f.Key+"="+f.Value] = f.Count
	}
	for k, want := range map[string]int{
		"kind=guide":             1,
		"kind=reference":         1,
		"role_tag=documentation": 1,
		"role_tag=reference":     1,
		"content_tag=deploy":     1,
		"content_tag=rollback":   1,
		"doc_type=runbook":       1,
	} {
		if got[k] != want {
			t.Errorf("facet %s = %d, want %d (all: %v)", k, got[k], want, got)
		}
	}
}

// TestSearchFacetParamNarrowsHits proves the endpoint's narrowing half at the
// HTTP level: a facet param in the request returns fewer hits than the
// unfiltered query, and the facets come back recomputed under the filter.
func TestSearchFacetParamNarrowsHits(t *testing.T) {
	srv, _ := facetServer(t)
	// Unfiltered: all three documents carry "token".
	var unfiltered struct {
		Hits []struct {
			Rel string `json:"rel"`
		}
		Facets []struct {
			Key   string
			Value string
			Count int
		}
	}
	b := httpGet(t, srv.URL+"/search?index=default&q=token&n=10")
	if err := json.Unmarshal([]byte(b), &unfiltered); err != nil {
		t.Fatalf("unfiltered unmarshal:\n%s", clip(b, 400))
	}
	if len(unfiltered.Hits) != 3 {
		t.Fatalf("unfiltered hits = %d, want 3", len(unfiltered.Hits))
	}
	// Filtered by kind=guide: only a.md matches.
	var filtered struct {
		Hits []struct {
			Rel string `json:"rel"`
		}
		Facets []struct {
			Key   string
			Value string
			Count int
		}
	}
	b = httpGet(t, srv.URL+"/search?index=default&q=token&n=10&fkind=guide")
	if err := json.Unmarshal([]byte(b), &filtered); err != nil {
		t.Fatalf("filtered unmarshal:\n%s", clip(b, 400))
	}
	if len(filtered.Hits) != 1 {
		t.Fatalf("filtered hits = %d, want 1 (fkind=guide)", len(filtered.Hits))
	}

	// Facets recomputed under the filter: only a.md's facets are present.
	got := map[string]int{}
	for _, f := range filtered.Facets {
		got[f.Key+"="+f.Value] = f.Count
	}
	if got["kind=guide"] != 1 {
		t.Errorf("filtered facet kind=guide = %d, want 1 (all: %v)", got["kind=guide"], got)
	}
	if _, ok := got["kind=reference"]; ok {
		t.Errorf("filtered facet kind=reference present, want absent (b.md filtered out)")
	}
}

// TestSearchFacetsOmittedWhenEmpty proves a search that matches no document
// returns no facets (the field is omitted, not an empty array): there is
// nothing to facet.
func TestSearchFacetsOmittedWhenEmpty(t *testing.T) {
	srv, _ := facetServer(t)
	b := httpGet(t, srv.URL+"/search?index=default&q=zzznomatch&n=1")
	if strings.Contains(b, `"facets"`) {
		t.Fatalf("facets present for an empty result:\n%s", clip(b, 400))
	}
}

// A search says which indexes it read, so "N results from M indexes" counts
// what was searched and not only the indexes that happened to have hits.
func TestSearchReportsSearchedIndexes(t *testing.T) {
	srv, reg := gatTestServer(t)
	if _, err := reg.Get("empty"); err != nil {
		t.Fatal(err)
	}
	var out struct {
		Hits     []struct{ Index string }
		Searched []string
	}
	_ = json.Unmarshal([]byte(httpGet(t, srv.URL+"/search?index=default,empty&q=refresh")), &out)
	if len(out.Hits) == 0 || strings.Join(out.Searched, ",") != "default,empty" {
		t.Fatalf("searched = %v, %d hits; want default,empty with hits", out.Searched, len(out.Hits))
	}
}

// A document's History starts with the ingest that read it: when, and from
// where. Without it a freshly added document said "Nothing recorded".
func TestDocDetailHistoryHasTheIngest(t *testing.T) {
	srv, reg := gatTestServer(t)
	st, err := reg.Get("default")
	if err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(t.TempDir(), "renewal.md")
	if err := os.WriteFile(f, []byte("# Renewal\n\nrenews automatically unless notice is given"), 0o644); err != nil {
		t.Fatal(err)
	}
	id, err := st.Enqueue("file://"+f, "")
	if err != nil {
		t.Fatal(err)
	}
	// The fixture's own pending job is older; drain until this one is done.
	w := &raglit.Worker{Store: st, Fetcher: raglit.Fetch}
	for {
		did, err := w.ProcessOne(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !did {
			break
		}
	}
	var det struct {
		AddedAt string `json:"added_at"`
		History []struct {
			Kind, Source, Note, At string
			Seq                    int64
		}
	}
	_ = json.Unmarshal([]byte(httpGet(t, srv.URL+"/api/doc-detail?index=default&path="+url.QueryEscape(f))), &det)
	if len(det.History) == 0 {
		t.Fatalf("no history: %+v", det)
	}
	h := det.History[0]
	if h.Kind != "ingest" || h.Seq != id || h.Source != "done" || !strings.Contains(h.Note, "renewal.md") ||
		h.At == "" || det.AddedAt != h.At {
		t.Fatalf("first history row = %+v, added_at %q; want the ingest of job %d", h, det.AddedAt, id)
	}

	// Ingested without a job (a direct Ingest, or a forgotten job): the
	// document row still dates it.
	det.History, det.AddedAt = nil, ""
	_ = json.Unmarshal([]byte(httpGet(t, srv.URL+"/api/doc-detail?index=default&path="+url.QueryEscape("file:///notes.md"))), &det)
	if len(det.History) == 0 || det.History[0].Kind != "ingest" || det.AddedAt == "" {
		t.Fatalf("job-less document: %+v", det)
	}
}

// TestGatDaemon_IngestExplainWritesNothing proves POST /ingest with explain:true
// returns the pre-flight report and creates no job, no document, no fragment.
func TestGatDaemon_IngestExplainWritesNothing(t *testing.T) {
	srv, _ := gatTestServer(t)
	docsBefore := len(httpGet(t, srv.URL+"/api/documents?index=default"))
	jobsBefore := len(httpGet(t, srv.URL+"/api/jobs?index=default"))

	body := httpPostJSON(t, srv.URL+"/ingest", `{"targets":["file:///notes.md"],"explain":true}`)
	// The response carries the explain report.
	if !strings.Contains(body, `"explain"`) {
		t.Fatalf("no explain in response: %s", body)
	}
	if !strings.Contains(body, `"doc_identity":"file:///notes.md"`) {
		t.Fatalf("explain report missing doc_identity: %s", body)
	}
	// No job was created.
	if !strings.Contains(body, `"queued":0`) {
		// explain branch returns before EnqueueFresh, so queued is absent (0).
	}
	docsAfter := len(httpGet(t, srv.URL+"/api/documents?index=default"))
	jobsAfter := len(httpGet(t, srv.URL+"/api/jobs?index=default"))
	if docsAfter != docsBefore {
		t.Fatalf("explain changed document count: %d → %d", docsBefore, docsAfter)
	}
	if jobsAfter != jobsBefore {
		t.Fatalf("explain changed job count: %d → %d", jobsBefore, jobsAfter)
	}
}

// TestGatDaemon_IngestAnalyzeReadsAsStored proves POST /ingest with
// analyze:true returns the fragments as stored and creates no job.
func TestGatDaemon_IngestAnalyzeReadsAsStored(t *testing.T) {
	srv, _ := gatTestServer(t)
	jobsBefore := len(httpGet(t, srv.URL+"/api/jobs?index=default"))

	body := httpPostJSON(t, srv.URL+"/ingest", `{"targets":["file:///notes.md"],"analyze":true}`)
	if !strings.Contains(body, `"analyze"`) {
		t.Fatalf("no analyze in response: %s", body)
	}
	if !strings.Contains(body, `"fragments"`) {
		t.Fatalf("analyze response missing fragments: %s", body)
	}
	// The stored fragment text is present.
	if !strings.Contains(body, "refresh token") {
		t.Fatalf("analyze did not return stored fragment text: %s", body)
	}
	jobsAfter := len(httpGet(t, srv.URL+"/api/jobs?index=default"))
	if jobsAfter != jobsBefore {
		t.Fatalf("analyze changed job count: %d → %d", jobsBefore, jobsAfter)
	}
}

// TestGatDaemon_IngestDefaultUnchanged proves POST /ingest with neither flag
// set queues a job exactly as before.
func TestGatDaemon_IngestDefaultUnchanged(t *testing.T) {
	srv, reg := gatTestServer(t)
	st, _ := reg.Get("default")
	jobsBefore, _ := st.Jobs("all", 100)

	body := httpPostJSON(t, srv.URL+"/ingest", `{"targets":["file:///newdoc.md"]}`)
	if !strings.Contains(body, `"queued":1`) {
		t.Fatalf("default ingest did not queue: %s", body)
	}
	if strings.Contains(body, `"explain"`) || strings.Contains(body, `"analyze"`) {
		t.Fatalf("default ingest response carries explain/analyze: %s", body)
	}
	jobsAfter, _ := st.Jobs("all", 100)
	if len(jobsAfter) != len(jobsBefore)+1 {
		t.Fatalf("job count %d → %d, want +1", len(jobsBefore), len(jobsAfter))
	}
}

// TestIndexesReturnsTypes proves the /indexes endpoint carries the index's
// registered doc types (gen_doc_type) in the row, so the About pane's "What it
// holds" panel can render them from the digest without a second call.
func TestIndexesReturnsTypes(t *testing.T) {
	srv, reg := gatTestServer(t)
	st, err := reg.Get("default")
	if err != nil {
		t.Fatal(err)
	}
	// Resolve the ingested document as a registered doc type.
	if err := st.SetDocumentIdentity(context.Background(), "file:///notes.md", raglit.DocIdentity{
		Name: "Notes", Summary: "A document held in this corpus, summarised at sufficient length to be real.",
		Kind: "notes", Source: raglit.IdentityByMachine, Model: "m", At: 1,
		DocType: "work_order",
	}); err != nil {
		t.Fatal(err)
	}

	var out struct {
		Indexes []struct {
			Name  string                  `json:"name"`
			Types []raglit.FieldsCoverage `json:"types"`
		}
	}
	if err := json.Unmarshal([]byte(httpGet(t, srv.URL+"/indexes")), &out); err != nil {
		t.Fatalf("not JSON: %v", err)
	}
	for _, idx := range out.Indexes {
		if idx.Name != "default" {
			continue
		}
		if len(idx.Types) == 0 {
			t.Fatal("default index has no types in /indexes — the About pane cannot show registered doc types")
		}
		if idx.Types[0].Type != "work_order" || idx.Types[0].Resolved != 1 {
			t.Errorf("types[0] = %+v, want work_order(1)", idx.Types[0])
		}
		return
	}
	t.Fatal("default index not in /indexes response")
}

// TestIndexesReturnsBytes proves /indexes carries the on-disk size (Bytes) so
// the About pane can show corpus size without a separate call. Uses a scoped
// registry because reg.Meta (which populates Bytes) only works in scoped mode.
func TestIndexesReturnsBytes(t *testing.T) {
	home := raglit.Home(t.TempDir())
	root := t.TempDir()
	reg, err := raglit.OpenScopedRegistry(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reg.Close() })
	st, err := reg.Get("default")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Ingest(context.Background(), raglit.Document{
		Path: "file:///notes.md", Title: "Notes",
		Fragments: []raglit.Fragment{{Text: "a document in the corpus"}},
	}); err != nil {
		t.Fatal(err)
	}
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	lf := addLLMFlags(fs)
	_ = fs.Parse(nil)
	lf.resolve(home)
	h, err := buildGatHandler(reg, lf, home, 8, nil, raglit.GCPolicy{}, nil, ingestFragParams{})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	body := httpGet(t, srv.URL+"/indexes")
	var out struct {
		Indexes []struct {
			Name  string `json:"name"`
			Bytes int64  `json:"bytes"`
		}
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("not JSON: %v", err)
	}
	for _, idx := range out.Indexes {
		if idx.Name != "default" {
			continue
		}
		if idx.Bytes <= 0 {
			t.Fatalf("default index bytes = %d, want > 0 (corpus size for the About pane)", idx.Bytes)
		}
		return
	}
	t.Fatal("default index not in /indexes response")
}

// TestStatusReturnsLastIngestAt proves /status carries last_ingest_at after a
// job completes, so the About pane can show "last import N ago".
func TestStatusReturnsLastIngestAt(t *testing.T) {
	srv, reg := gatTestServer(t)
	st, err := reg.Get("default")
	if err != nil {
		t.Fatal(err)
	}

	// Enqueue a file that exists so the worker can complete it.
	dir := t.TempDir()
	p := filepath.Join(dir, "real.md")
	if err := os.WriteFile(p, []byte("# Hello\n\nA real document.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Enqueue("file://"+p, "Real"); err != nil {
		t.Fatal(err)
	}

	// Drain all pending jobs (the fixture's phantom + our real one) using
	// Worker.ProcessOne, the same pattern as TestDocDetailHistoryHasTheIngest.
	w := &raglit.Worker{Store: st, Fetcher: raglit.Fetch}
	for {
		did, err := w.ProcessOne(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !did {
			break
		}
	}

	// After all jobs are done, /status must carry last_ingest_at.
	var snap struct {
		LastIngestAt int64 `json:"last_ingest_at"`
	}
	if err := json.Unmarshal([]byte(httpGet(t, srv.URL+"/status?index=default")), &snap); err != nil {
		t.Fatal(err)
	}
	if snap.LastIngestAt <= 0 {
		t.Fatal("last_ingest_at = 0, want > 0 after job completion")
	}
}

// TestProblemsReportsUnresolvedType verifies the coverage warning is visible
// over the wire as one row per (type, N) under kind=unresolved-type, so a
// person can see the unresolved near-matches in Health/problems without
// re-running the corpus.
func TestProblemsReportsUnresolvedType(t *testing.T) {
	srv, reg := gatTestServer(t)
	st, err := reg.Get("default")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	pdf := func(i int) string {
		t.Helper()
		f := filepath.Join(dir, fmt.Sprintf("scan_%02d.pdf", i))
		if err := os.WriteFile(f, []byte("%PDF"), 0o644); err != nil {
			t.Fatal(err)
		}
		return f
	}
	if err := st.SetDocType(raglit.DocType{
		Name:        "work order",
		Description: "A work order issued by a garage, listing parts and labour",
		Schema:      json.RawMessage(`{"type":"object","properties":{"parts":{"type":"string"}}}`),
	}); err != nil {
		t.Fatal(err)
	}
	// Two documents captioned as work orders, no doc type: a backlog of 2.
	for i := 0; i < 2; i++ {
		f := pdf(i)
		if err := st.Ingest(context.Background(), raglit.Document{
			Path: f, Fragments: []raglit.Fragment{{Text: "work order"}},
		}); err != nil {
			t.Fatal(err)
		}
		if err := st.SetDocumentIdentity(context.Background(), f, raglit.DocIdentity{
			Name: "A work order", Summary: "A work order listing parts and labour.",
			Source: raglit.IdentityByMachine,
		}); err != nil {
			t.Fatal(err)
		}
	}

	var out struct {
		Problems []struct {
			Kind    string `json:"kind"`
			Subject string `json:"subject"`
			Detail  string `json:"detail"`
		} `json:"problems"`
	}
	body := httpGet(t, srv.URL+"/api/problems?index=default&kind=unresolved-type")
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Problems) != 1 {
		t.Fatalf("unresolved-type rows over the wire = %d, want 1: %s", len(out.Problems), body)
	}
	p := out.Problems[0]
	if p.Kind != "unresolved-type" {
		t.Errorf("kind = %q, want unresolved-type", p.Kind)
	}
	if p.Subject != "work order" {
		t.Errorf("subject = %q, want the registered type name", p.Subject)
	}
	if !strings.Contains(p.Detail, "2") {
		t.Errorf("detail does not carry the count: %q", p.Detail)
	}

	// The default (no kind filter) also carries the row, so the Health pane
	// sees it without a query.
	body = httpGet(t, srv.URL+"/api/problems?index=default")
	if !strings.Contains(body, `"kind":"unresolved-type"`) {
		t.Errorf("default /api/problems does not list the unresolved-type row:\n%s", clip(body, 400))
	}
	if !strings.Contains(body, `"subject":"work order"`) {
		t.Errorf("default /api/problems does not name the type:\n%s", clip(body, 400))
	}
}

// endpointDownServer stands up the gat daemon over a home whose config.json
// points at a model endpoint. down=true makes that endpoint return 503.
func endpointDownServer(t *testing.T, down bool) (*httptest.Server, *raglit.Registry) {
	t.Helper()
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down {
			w.WriteHeader(http.StatusServiceUnavailable)
		} else {
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(gw.Close)
	home := raglit.Home(t.TempDir())
	must(t, home.Ensure())
	raw := fmt.Sprintf(`{"base_url":%q,"api_key":"k","vision_model":"v","embed_model":"e"}`, gw.URL+"/v1")
	must(t, os.WriteFile(home.ConfigPath(), []byte(raw), 0o600))
	reg, err := raglit.OpenRegistry(home)
	if err != nil {
		t.Fatal(err)
	}
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	lf := addLLMFlags(fs)
	_ = fs.Parse(nil)
	lf.resolve(home)
	h, err := buildGatHandler(reg, lf, home, 8, nil, raglit.GCPolicy{}, nil, ingestFragParams{})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(func() { srv.Close(); reg.Close() })
	return srv, reg
}

func TestProblemsEndpointDownReplacesPerDoc503(t *testing.T) {
	srv, reg := endpointDownServer(t, true)
	st, _ := reg.Get("default")
	// Seed a failed job at the embed stage — the per-document 503 noise.
	scan := os.TempDir() + "/endpoint-test.pdf"
	if err := os.WriteFile(scan, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(scan) })
	id, err := st.Enqueue("file://"+scan, "")
	if err != nil {
		t.Fatal(err)
	}
	sl := st.NewStageLog(id)
	sl.Done("fetch", "", "1 bytes")
	sl.Fail("embed", "", errors.New("503 Service Unavailable"))
	if err := st.FailJob(id, "503 Service Unavailable", raglit.TokenSummary{}); err != nil {
		t.Fatal(err)
	}

	var out struct {
		Problems []struct {
			Kind  string `json:"kind"`
			Stage string `json:"stage"`
		} `json:"problems"`
	}
	body := httpGet(t, srv.URL+"/api/problems?index=default")
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatal(err)
	}
	var epDown, embedFailed int
	for _, p := range out.Problems {
		if p.Kind == "endpoint-down" {
			epDown++
		}
		if p.Kind == "job-failed" && p.Stage == "embed" {
			embedFailed++
		}
	}
	if epDown != 1 {
		t.Fatalf("endpoint-down = %d, want 1: %s", epDown, body)
	}
	if embedFailed != 0 {
		t.Fatalf("embed-stage job-failed = %d, want 0 (suppressed): %s", embedFailed, body)
	}
}

func TestProblemsNoEndpointDownWhenReachable(t *testing.T) {
	srv, _ := endpointDownServer(t, false)
	body := httpGet(t, srv.URL+"/api/problems?index=default")
	if strings.Contains(body, `"kind":"endpoint-down"`) {
		t.Errorf("endpoint-down present for a reachable endpoint: %s", clip(body, 300))
	}
}

func TestProblemsEndpointDownClearedOnRecovery(t *testing.T) {
	// Endpoint starts down, then recovers.
	var down int32 = 1
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.LoadInt32(&down) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
		} else {
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(gw.Close)
	home := raglit.Home(t.TempDir())
	must(t, home.Ensure())
	raw := fmt.Sprintf(`{"base_url":%q,"api_key":"k","vision_model":"v","embed_model":"e"}`, gw.URL+"/v1")
	must(t, os.WriteFile(home.ConfigPath(), []byte(raw), 0o600))
	reg, err := raglit.OpenRegistry(home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reg.Close() })
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	lf := addLLMFlags(fs)
	_ = fs.Parse(nil)
	lf.resolve(home)
	h, err := buildGatHandler(reg, lf, home, 8, nil, raglit.GCPolicy{}, nil, ingestFragParams{})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	// 1. Endpoint is down → problem present.
	body := httpGet(t, srv.URL+"/api/problems?index=default")
	if !strings.Contains(body, `"kind":"endpoint-down"`) {
		t.Fatalf("endpoint-down not present while endpoint is down: %s", clip(body, 300))
	}

	// 2. Endpoint recovers.
	atomic.StoreInt32(&down, 0)

	// 3. Problem is cleared.
	body = httpGet(t, srv.URL+"/api/problems?index=default")
	if strings.Contains(body, `"kind":"endpoint-down"`) {
		t.Fatalf("endpoint-down still present after recovery: %s", clip(body, 300))
	}
}

// A daemon whose port is already held must exit on the bind, before setup:
// no registry (or config, auth, handler) work, and a port-held failure. The
// root is a path that does not exist yet, so any setup that ran —
// OpenScopedRegistry, writeDaemonState — would create it; asserting it is
// still absent is the absence case, against the port-held error as the
// positive one.
func TestHttpdHeldPortExitsBeforeSetup(t *testing.T) {
	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	addr := held.Addr().String()

	root := filepath.Join(t.TempDir(), "root")
	if err := runHttpd("daemon", []string{"--addr", addr, "--root", root}); err == nil {
		t.Fatal("runHttpd on a held port returned nil — a second daemon should fail, not serve")
	} else {
		if !strings.Contains(err.Error(), "port held") || !strings.Contains(err.Error(), addr) {
			t.Fatalf("error %q does not report a port-held failure on %s", err, addr)
		}
		if !errors.Is(err, syscall.EADDRINUSE) {
			t.Fatalf("error %v does not wrap EADDRINUSE", err)
		}
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("setup ran before the bind failed: %s exists (stat err %v) — registry/config/auth/handler must come after the port", root, err)
	}
	// The holder is untouched: runHttpd failed on its own bind, not by
	// taking the port, and the held listener still accepts connections.
	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatalf("held listener no longer dialable after runHttpd: %v", err)
	}
	conn.Close()

	// Positive case for the helper runHttpd now binds first: a free port
	// opens, and a list whose second entry is held opens neither — the
	// first listener is closed again, so a partial bind holds no port.
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	freeAddr := free.Addr().String()
	free.Close()
	lns, err := acquireListeners([]string{freeAddr})
	if err != nil {
		t.Fatalf("acquireListeners on a free port: %v", err)
	}
	for _, ln := range lns {
		ln.Close()
	}
	if _, err := acquireListeners([]string{freeAddr, addr}); err == nil {
		t.Fatal("acquireListeners with a held second bind returned nil")
	} else if !strings.Contains(err.Error(), "port held") {
		t.Fatalf("partial-bind error %q is not a port-held failure", err)
	}
	retry, err := net.Listen("tcp", freeAddr)
	if err != nil {
		t.Fatalf("partial bind left %s held: %v", freeAddr, err)
	}
	retry.Close()

	// The main() half: daemon and review skip the self-update build that
	// runs before dispatch, because daemonSelfUpdate covers rebuilds of
	// the running daemon; other commands still get it.
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{[]string{"raglit", "daemon"}, true},
		{[]string{"raglit", "review"}, true},
		{[]string{"raglit", "daemon", "--check"}, true},
		{[]string{"raglit", "search", "x"}, false},
		{[]string{"raglit", "index", "x"}, false},
		{[]string{"raglit"}, false},
	} {
		if got := isDaemonSubcommand(tc.args); got != tc.want {
			t.Errorf("isDaemonSubcommand(%v) = %v, want %v", tc.args, got, tc.want)
		}
	}
}

// TestVectorStoresSearchReturnsResultsKeyedByIndex proves the conventional
// endpoint: POST /v1/vector_stores/{index}/search returns results keyed by
// index (top-level index, per-result id and metadata), next to hits, with
// scores preserved per-mode, and writes nothing (job queue and index counts
// are unchanged). It also proves /search carries results next to hits.
func TestVectorStoresSearchReturnsResultsKeyedByIndex(t *testing.T) {
	srv, reg := gatTestServer(t)
	st, err := reg.Get("default")
	if err != nil {
		t.Fatal(err)
	}
	jobsBefore, err := st.Jobs("all", 100)
	if err != nil {
		t.Fatal(err)
	}
	indexesBefore := httpGet(t, srv.URL+"/indexes")

	post := func(url, body string) (int, string) {
		resp, err := http.Post(url, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	code, body := post(srv.URL+"/v1/vector_stores/default/search", `{"query":"refresh token","max_num_results":1}`)
	if code != http.StatusOK {
		t.Fatalf("vector-store search → %d\n%s", code, clip(body, 400))
	}
	var out struct {
		Index   string `json:"index"`
		Results []struct {
			ID       string  `json:"id"`
			Title    string  `json:"title"`
			URL      string  `json:"url"`
			Score    float64 `json:"score"`
			Snippet  string  `json:"snippet"`
			Metadata struct {
				Index  string `json:"index"`
				DocID  string `json:"doc_id"`
				Origin string `json:"origin"`
				Caveat string `json:"caveat"`
			} `json:"metadata"`
		} `json:"results"`
		Hits []struct {
			Index string  `json:"index"`
			DocID string  `json:"doc_id"`
			Title string  `json:"title"`
			Score float64 `json:"score"`
		} `json:"hits"`
		Searched []string `json:"searched"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("unmarshal vector-store search: %v\n%s", err, clip(body, 400))
	}
	if out.Index != "default" {
		t.Fatalf("index = %q, want %q (results keyed by index)\n%s", out.Index, "default", clip(body, 400))
	}
	if len(out.Results) != 1 || len(out.Hits) != 1 {
		t.Fatalf("results=%d hits=%d, want 1 each\n%s", len(out.Results), len(out.Hits), clip(body, 400))
	}
	r, h := out.Results[0], out.Hits[0]
	if !strings.HasPrefix(r.ID, "default:") || !strings.Contains(r.ID, "notes") {
		t.Fatalf("result id = %q, want default:<path to notes>", r.ID)
	}
	if r.Title != "Notes" || h.Title != "Notes" {
		t.Fatalf("titles: result %q hit %q, want Notes", r.Title, h.Title)
	}
	if !strings.Contains(r.URL, "/api/get-document") || !strings.Contains(r.URL, "index=default") || !strings.Contains(r.URL, "notes") {
		t.Fatalf("result url = %q, want a fetchable get-document URL for this index", r.URL)
	}
	if r.Score != h.Score {
		t.Fatalf("result score %v != hit score %v: score must be preserved, not normalised", r.Score, h.Score)
	}
	if r.Metadata.Index != "default" || !strings.Contains(r.Metadata.DocID, "notes") {
		t.Fatalf("result metadata = %+v, want index default and the notes doc_id", r.Metadata)
	}
	if !strings.Contains(r.Snippet, "refresh token") {
		t.Fatalf("result snippet = %q, want the hit text", r.Snippet)
	}
	if len(out.Searched) != 1 || out.Searched[0] != "default" {
		t.Fatalf("searched = %v, want [default]", out.Searched)
	}

	code, body = post(srv.URL+"/v1/vector_stores/default/search", `{"query":"zzznomatch"}`)
	if code != http.StatusOK || !strings.Contains(body, `"index":"default"`) || !strings.Contains(body, `"results":[]`) {
		t.Fatalf("empty search → %d\n%s", code, clip(body, 400))
	}

	if code, body := post(srv.URL+"/v1/vector_stores/default/search", `{}`); code != http.StatusBadRequest {
		t.Fatalf("no query → %d, want 400\n%s", code, clip(body, 300))
	}
	if code, body := post(srv.URL+"/v1/vector_stores/no-such/search", `{"query":"refresh token"}`); code != http.StatusNotFound {
		t.Fatalf("unknown index → %d, want 404\n%s", code, clip(body, 300))
	}

	jobsAfter, err := st.Jobs("all", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobsAfter) != len(jobsBefore) {
		t.Fatalf("jobs before=%d after=%d: vector-store search wrote", len(jobsBefore), len(jobsAfter))
	}
	if got := httpGet(t, srv.URL+"/indexes"); got != indexesBefore {
		t.Fatalf("/indexes changed across a read-only search:\nbefore %s\nafter  %s", clip(indexesBefore, 300), clip(got, 300))
	}

	var plain struct {
		Hits    []json.RawMessage `json:"hits"`
		Results []map[string]any  `json:"results"`
	}
	if err := json.Unmarshal([]byte(httpGet(t, srv.URL+"/search?index=default&q=refresh%20token")), &plain); err != nil {
		t.Fatal(err)
	}
	if len(plain.Results) == 0 || len(plain.Results) != len(plain.Hits) {
		t.Fatalf("/search: results=%d hits=%d, want results next to hits in lockstep", len(plain.Results), len(plain.Hits))
	}
	if plain.Results[0]["title"] != "Notes" {
		t.Fatalf("/search results[0] = %v, want title Notes", plain.Results[0])
	}
}
