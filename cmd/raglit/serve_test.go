package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	mcpclient "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/iodesystems/agentkit/ragnotify"
	"github.com/iodesystems/raglit"
)

// Loop-closure: raglit's MCP `search` output must be parseable by agentkit's
// ragnotify.ParseHits, so ONE raglit server drives both the explicit tool and
// the proactive DocFinder channel. This pins the shared wire contract in code.
func TestServeOutput_ParsedByRagnotify(t *testing.T) {
	s, err := raglit.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Ingest(context.Background(), raglit.Document{Path: "auth.md", Title: "Auth", Fragments: []raglit.Fragment{
		{Page: 3, Ord: 0, Text: "the refresh token rotates on each use"},
	}}); err != nil {
		t.Fatal(err)
	}
	hits, err := s.Search("refresh token", 5)
	if err != nil || len(hits) == 0 {
		t.Fatalf("search: %v (%d hits)", err, len(hits))
	}

	// The MCP `search` handler renders the daemon's full hitRow shape (with
	// score) and trims it via trimSearchHits before it reaches a client. Feed the
	// TRIMMED output to ParseHits — the economical shape a ragnotify consumer
	// actually receives — not the untrimmed renderer, so the test exercises the
	// trim: it passes against the trim and fails if the trim is removed.
	rows := make([]hitRow, len(hits))
	for i, h := range hits {
		rows[i] = hitRow{
			Index:        "default",
			DocID:        h.Path,
			Title:        h.Title,
			Page:         h.Page,
			Score:        h.Score,
			Snippet:      h.Text,
			Origin:       h.Origin,
			Rel:          h.Path,
			Similarity:   h.Similarity,
			MatchedTerms: h.Matched,
			QueryTerms:   h.QueryTerms,
		}
	}
	full, err := json.Marshal(map[string]any{"hits": rows})
	if err != nil {
		t.Fatal(err)
	}
	payload := trimSearchHits(full)

	parsed, err := ragnotify.ParseHits(string(payload))
	if err != nil {
		t.Fatalf("ragnotify could not parse raglit output: %v\npayload: %s", err, payload)
	}
	if len(parsed) != 1 {
		t.Fatalf("want 1 DocHit, got %d", len(parsed))
	}
	// The stable fields survive the trim unrenamed; score is an internal field
	// the economical trim drops, so it parses to 0 (a trimmed hit carries no
	// score for a client-side MinScore cut — the server's ranking + MaxHits do
	// the trimming).
	if parsed[0].DocID != "auth.md" || parsed[0].Title != "Auth" || parsed[0].Line == "" || parsed[0].Score != 0 {
		t.Fatalf("round-trip lost fields or kept an internal field: %+v", parsed[0])
	}
}

// F42: search and fetch carry an output schema and a read-only annotation,
// so a client inspecting the tool definitions sees the result shape and
// that calling them writes nothing.
func TestSearchAndFetchToolsCarryOutputSchemaAndReadOnlyAnnotation(t *testing.T) {
	s := server.NewMCPServer("t", "0")
	addRaglitTools(s, daemonToolHandlers("http://x", 8, "p", nil))
	// Inspect the tools as a client does, over the wire: GetTool returns a
	// server-side wrapper, but ListTools returns the mcp.Tool a client sees.
	srv := httptest.NewServer(server.NewStreamableHTTPServer(s, server.WithStateLess(true)))
	defer srv.Close()
	c, err := mcpclient.NewStreamableHttpClient(srv.URL, transport.WithHTTPHeaders(map[string]string{"Authorization": "Bearer x"}))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx := context.Background()
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	initReq := mcp.InitializeRequest{}
	initReq.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	initReq.Params.ClientInfo = mcp.Implementation{Name: "test", Version: "0"}
	if _, err := c.Initialize(ctx, initReq); err != nil {
		t.Fatal(err)
	}
	listed, err := c.ListTools(ctx, mcp.ListToolsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]mcp.Tool{}
	for _, tl := range listed.Tools {
		byName[tl.Name] = tl
	}
	for _, tc := range []struct {
		name  string
		props []string
	}{
		{"search", []string{"hits", "results"}},
		{"fetch", []string{"id", "title", "text", "url", "metadata"}},
	} {
		tool, ok := byName[tc.name]
		if !ok {
			t.Fatalf("%s tool not listed", tc.name)
		}
		if tool.OutputSchema.Properties == nil {
			t.Errorf("%s tool has no output schema properties", tc.name)
			continue
		}
		for _, p := range tc.props {
			if _, ok := tool.OutputSchema.Properties[p]; !ok {
				t.Errorf("%s output schema missing %q: %v", tc.name, p, tool.OutputSchema.Properties)
			}
		}
		if tool.Annotations.ReadOnlyHint == nil {
			t.Errorf("%s tool annotations have no readOnlyHint", tc.name)
		} else if !*tool.Annotations.ReadOnlyHint {
			t.Errorf("%s readOnlyHint is false, want true", tc.name)
		}
	}
}
