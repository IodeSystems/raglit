package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	flag "github.com/spf13/pflag"

	"github.com/iodesystems/raglit"
)

func callTool(t *testing.T, h server.ToolHandlerFunc, args map[string]any) string {
	t.Helper()
	var req mcp.CallToolRequest
	req.Params.Arguments = args
	res, err := h(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Content) == 0 {
		t.Fatal("no content")
	}
	tc, ok := res.Content[0].(mcp.TextContent)
	if !ok {
		t.Fatalf("not text content: %T", res.Content[0])
	}
	if res.IsError {
		t.Fatalf("tool error: %s", tc.Text)
	}
	return tc.Text
}

// TestServeClient_ProxiesToDaemon drives the MCP client-mode tool handlers
// against a real gat daemon (httptest) and checks they return the daemon's data,
// $schema-stripped, in the tool contract shapes.
func TestServeClient_ProxiesToDaemon(t *testing.T) {
	srv, _ := gatTestServer(t)                   // seeds file:///notes.md ("…refresh token rotates…") + a pending job
	h := daemonToolHandlers(srv.URL, 8, "", nil) // ns="" → no namespacing (proxy contract unchanged)

	if out := callTool(t, h.listIndexes, nil); !strings.Contains(out, `"documents":1`) {
		t.Fatalf("list_indexes: %s", out)
	}
	if out := callTool(t, h.status, map[string]any{"index": "default"}); !strings.Contains(out, `"pending":1`) {
		t.Fatalf("index_status: %s", out)
	}
	// search: proxied hit, and huma's $schema must be stripped.
	out := callTool(t, h.search, map[string]any{"query": "refresh token", "index": "default"})
	if !strings.Contains(out, "notes.md") {
		t.Fatalf("search: %s", out)
	}
	if strings.Contains(out, "$schema") {
		t.Fatalf("search: $schema not stripped: %s", out)
	}
	if out := callTool(t, h.listDocuments, map[string]any{"name": "notes"}); !strings.Contains(out, "file:///notes.md") {
		t.Fatalf("list_documents: %s", out)
	}
	if out := callTool(t, h.getDocument, map[string]any{"path": "notes"}); !strings.Contains(out, "rotates on every use") {
		t.Fatalf("get_document: %s", out)
	}
	// ingest: reshaped into the {job_id,…} tool contract.
	if out := callTool(t, h.ingest, map[string]any{"url": "file:///new.md"}); !strings.Contains(out, `"job_id"`) {
		t.Fatalf("ingest: %s", out)
	}
}

func TestStripSchema(t *testing.T) {
	got := string(stripSchema([]byte(`{"$schema":"http://x/y.json","hits":[]}`)))
	if got != `{"hits":[]}` {
		t.Fatalf("stripSchema = %s", got)
	}
	// No $schema → unchanged.
	if got := string(stripSchema([]byte(`{"a":1}`))); got != `{"a":1}` {
		t.Fatalf("stripSchema passthrough = %s", got)
	}
}

// dun indexes 100+ files as one batch: paths[] in one ingest call, a missing
// path reported rather than failing the rest, and forget by either spelling.
func TestServeClient_BatchIngestAndForget(t *testing.T) {
	srv, _ := gatTestServer(t)
	h := daemonToolHandlers(srv.URL, 8, "", nil)

	dir := t.TempDir()
	for _, f := range []string{"a.md", "b.md"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("batch "+f), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	out := callTool(t, h.ingest, map[string]any{
		"index": "default", "paths": []any{dir, filepath.Join(dir, "gone.md")},
	})
	var r batchResult
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		t.Fatal(err)
	}
	if r.Queued != 2 || len(r.JobIDs) != 2 || len(r.Missing) != 1 {
		t.Fatalf("batch ingest = %s, want 2 queued and 1 missing", out)
	}

	out = callTool(t, h.forget, map[string]any{"index": "default", "paths": []any{"/notes.md"}})
	if !strings.Contains(out, `"forgotten":1`) {
		t.Fatalf("forget = %s", out)
	}
	if out := callTool(t, h.listDocuments, map[string]any{"name": "notes"}); strings.Contains(out, "notes.md") {
		t.Fatalf("file:///notes.md survived a forget of /notes.md: %s", out)
	}
}

// TestServeClient_IngestExplainAndAnalyze proves the MCP ingest tool passes
// explain/analyze through to the daemon and returns the reports.
func TestServeClient_IngestExplainAndAnalyze(t *testing.T) {
	srv, _ := gatTestServer(t)
	h := daemonToolHandlers(srv.URL, 8, "", nil)

	// explain: returns the pre-flight report, not a job.
	out := callTool(t, h.ingest, map[string]any{"url": "file:///notes.md", "explain": true})
	if !strings.Contains(out, "explain") {
		t.Fatalf("explain not in MCP response: %s", out)
	}
	if !strings.Contains(out, "doc_identity") {
		t.Fatalf("explain report missing doc_identity: %s", out)
	}

	// analyze: returns the stored fragments.
	out = callTool(t, h.ingest, map[string]any{"url": "file:///notes.md", "analyze": true})
	if !strings.Contains(out, "analyze") {
		t.Fatalf("analyze not in MCP response: %s", out)
	}
	if !strings.Contains(out, "fragments") {
		t.Fatalf("analyze response missing fragments: %s", out)
	}
}

// TestServeClient_ManageIndexBearerToken proves the proxied manage_index
// status path carries the daemon bearer token when the daemon has auth on:
// daemonControls.state makes two proxied GETs (/api/index/ignore and
// /indexes), and both must be authorised, not just the tool call as a whole.
// The daemon is built with daemonAuth (admin-token mode) and the client
// transport is installed the way main does it; the handler is then built
// exactly as serve builds it, with no extra trust step.
func TestServeClient_ManageIndexBearerToken(t *testing.T) {
	testAuthOnce.Do(func() {
		os.Setenv("RAGLIT_TOKEN", testToken)
		installDaemonAuth()
	})

	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, adminTokenFile), []byte(testToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reg, err := raglit.OpenRegistry(raglit.Home(root))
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
		Fragments: []raglit.Fragment{{Text: "the refresh token rotates on every use"}},
	}); err != nil {
		t.Fatal(err)
	}
	mw, _, err := daemonAuth(context.Background(), reg, nil, root)
	if err != nil {
		t.Fatal(err)
	}
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	lf := addLLMFlags(fs)
	_ = fs.Parse(nil)
	lf.resolve(raglit.Home(root))
	h, err := buildGatHandler(reg, lf, raglit.Home(root), 8, nil, raglit.GCPolicy{}, nil, ingestFragParams{})
	if err != nil {
		t.Fatalf("buildGatHandler: %v", err)
	}

	type seenReq struct{ method, path, auth string }
	var mu sync.Mutex
	var seen []seenReq
	record := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, seenReq{r.Method, r.URL.Path, r.Header.Get("Authorization")})
		mu.Unlock()
		mw(h).ServeHTTP(w, r)
	})
	srv := httptest.NewServer(record)
	t.Cleanup(srv.Close)

	// Auth is really on: before any handler is built, the daemon refuses an
	// unauthorised request. (The client transport only attaches a token to
	// trusted hosts, and this fresh server's host is not one yet.)
	if code, _ := doAs(t, "GET", srv.URL+"/indexes", "", ""); code != http.StatusUnauthorized {
		t.Fatalf("unauthorised GET /indexes: %d, want 401", code)
	}
	// Forget the probe: only requests the handler makes count below.
	mu.Lock()
	seen = nil
	mu.Unlock()

	out := callTool(t, daemonToolHandlers(srv.URL, 8, "", nil).manageIndex,
		map[string]any{"action": "status", "index": "default"})
	if !strings.Contains(out, `"index":"default"`) || !strings.Contains(out, `"paused":false`) || !strings.Contains(out, `"builtin"`) {
		t.Fatalf("status: %s", out)
	}

	mu.Lock()
	defer mu.Unlock()
	for _, path := range []string{"/api/index/ignore", "/indexes"} {
		var got []seenReq
		for _, s := range seen {
			if s.path == path {
				got = append(got, s)
			}
		}
		if len(got) == 0 {
			t.Fatalf("proxied status never called %s: seen %v", path, seen)
		}
		for _, s := range got {
			if s.method != http.MethodGet || s.auth != "Bearer "+testToken {
				t.Fatalf("%s %s carried Authorization %q, want GET with the daemon bearer token (seen %v)", s.method, s.path, s.auth, seen)
			}
		}
	}
}
