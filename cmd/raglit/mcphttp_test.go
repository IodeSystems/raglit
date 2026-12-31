package main

import (
	"context"
	"encoding/json"
	flag "github.com/spf13/pflag"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	mcpclient "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/iodesystems/agentkit/ragnotify"
	"github.com/iodesystems/raglit"
	"github.com/iodesystems/raglit/internal/testlong"
)

// mcpTestDaemon is a scoped daemon with real auth and /mcp mounted, holding one
// project index, one other project's index and one index with no project.
func mcpTestDaemon(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	d := newMCPDaemon(t)
	return d.srv, d.admin
}

type mcpDaemon struct {
	srv   *httptest.Server
	admin string
	reg   *raglit.Registry
	pool  *raglit.Pool
	watch *watcher
}

func newMCPDaemon(t *testing.T) *mcpDaemon {
	t.Helper()
	root := t.TempDir()
	reg, err := raglit.OpenScopedRegistry(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	mw, tokenPath, err := daemonAuth(ctx, reg, nil, root)
	if err != nil {
		t.Fatal(err)
	}
	adminTokenPath = tokenPath
	t.Cleanup(func() { adminTokenPath = "" })
	for name, word := range map[string]string{"other__secret": "walrus other", "legacy": "walrus legacy"} {
		st, err := reg.Get(name)
		if err != nil {
			t.Fatal(err)
		}
		must(t, st.Ingest(ctx, raglit.Document{Path: "file:///" + name + ".md", Title: name,
			Fragments: []raglit.Fragment{{Text: word}}}))
	}
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	lf := addLLMFlags(fs)
	_ = fs.Parse(nil)
	lf.resolve(raglit.Home(root))
	pool, err := raglit.OpenPool(root)
	if err != nil {
		t.Fatal(err)
	}
	w := newWatcher(reg, root, 0)
	h, err := buildGatHandler(reg, lf, raglit.Home(root), 8, pool, raglit.GCPolicy{}, w, ingestFragParams{})
	if err != nil {
		t.Fatal(err)
	}
	prev := http.DefaultTransport
	srv := httptest.NewServer(withMCP(reg, 8, h, mw))
	t.Cleanup(func() { srv.Close(); pool.Close(); reg.Close(); http.DefaultTransport = prev })
	raw, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	return &mcpDaemon{srv: srv, admin: strings.TrimSpace(string(raw)), reg: reg, pool: pool, watch: w}
}

// seedPooled gives an index a document whose work is in the shared pool.
func seedPooled(t *testing.T, d *mcpDaemon, index, hash string) {
	t.Helper()
	st, err := d.reg.Get(index)
	if err != nil {
		t.Fatal(err)
	}
	p := "file:///" + index + "-" + hash + ".md"
	must(t, st.Ingest(context.Background(), raglit.Document{Path: p, Title: "t", Fragments: []raglit.Fragment{{Text: "seed"}}}))
	must(t, st.SetDocumentHash(p, hash))
	must(t, d.pool.Put("recipe", hash, raglit.PooledDoc{}))
	must(t, os.MkdirAll(d.pool.FileDir(hash), 0o700))
}

func poolHas(t *testing.T, d *mcpDaemon, hash string) bool {
	t.Helper()
	_, ok, err := d.pool.Get("recipe", hash)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

func mcpSession(t *testing.T, url, token string) (*mcpclient.Client, error) {
	t.Helper()
	c, err := mcpclient.NewStreamableHttpClient(url,
		transport.WithHTTPHeaders(map[string]string{"Authorization": "Bearer " + token}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	ctx := context.Background()
	if err := c.Start(ctx); err != nil {
		return nil, err
	}
	req := mcp.InitializeRequest{}
	req.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	req.Params.ClientInfo = mcp.Implementation{Name: "test", Version: "0"}
	if _, err := c.Initialize(ctx, req); err != nil {
		return nil, err
	}
	return c, nil
}

// mcpCall returns a tool's text and whether it was a tool error.
func mcpCall(t *testing.T, c *mcpclient.Client, tool string, args map[string]any) (string, bool) {
	t.Helper()
	req := mcp.CallToolRequest{}
	req.Params.Name, req.Params.Arguments = tool, args
	res, err := c.CallTool(context.Background(), req)
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	var b strings.Builder
	for _, x := range res.Content {
		if tc, ok := x.(mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String(), res.IsError
}

func mintProject(t *testing.T, srv *httptest.Server, admin, name string, create bool, roots ...string) (int, string) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"project": name, "create": create, "roots": roots})
	code, out := doAs(t, "POST", srv.URL+"/api/projects/keys", admin, string(body))
	var r struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal([]byte(out), &r)
	return code, r.Token
}

func TestMCPHTTP_ProjectKeyIsProjectScope(t *testing.T) {
	srv, admin := mcpTestDaemon(t)
	code, key := mintProject(t, srv, admin, "acme", true)
	if code != http.StatusOK || key == "" {
		t.Fatalf("create: %d", code)
	}

	c, err := mcpSession(t, srv.URL+"/mcp/acme", key)
	if err != nil {
		t.Fatal(err)
	}
	tools, err := c.ListTools(context.Background(), mcp.ListToolsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) == 0 {
		t.Fatal("no tools")
	}

	// Its own project has nothing yet, and no other project's text shows.
	if out, isErr := mcpCall(t, c, "search", map[string]any{"query": "walrus"}); isErr || strings.Contains(out, "other") || strings.Contains(out, "legacy") {
		t.Errorf("search: err=%v %s", isErr, out)
	}
	if out, _ := mcpCall(t, c, "search", map[string]any{"query": "walrus", "index": "other:secret"}); strings.Contains(out, "walrus") {
		t.Errorf("named another project's index: %s", out)
	}
	if out, _ := mcpCall(t, c, "search", map[string]any{"query": "walrus", "index": ":legacy"}); strings.Contains(out, "walrus") {
		t.Errorf("named a root index: %s", out)
	}
	if out, _ := mcpCall(t, c, "list_indexes", nil); strings.Contains(out, "secret") || strings.Contains(out, "legacy") {
		t.Errorf("list_indexes: %s", out)
	}

	// Another project's URL does not exist for this key, and no key is no entry.
	if _, err := mcpSession(t, srv.URL+"/mcp/other", key); err == nil {
		t.Error("a key opened another project's URL")
	}
	if _, err := mcpSession(t, srv.URL+"/mcp/root", key); err == nil {
		t.Error("a project key opened /mcp/root")
	}
	if _, err := mcpSession(t, srv.URL+"/mcp/acme", "wrong"); err == nil {
		t.Error("a wrong token opened a project")
	}
}

// The handler stats paths before the daemon's admin check, so the refusal has to
// come first or a key could ask which files exist.
func TestMCPHTTP_ProjectKeyCannotProbeHostFiles(t *testing.T) {
	srv, admin := mcpTestDaemon(t)
	_, key := mintProject(t, srv, admin, "acme", true)
	c, err := mcpSession(t, srv.URL+"/mcp/acme", key)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/etc/passwd", "/no/such/file"} {
		out, isErr := mcpCall(t, c, "ingest", map[string]any{"paths": []string{p}})
		if !isErr || strings.Contains(out, "missing") {
			t.Errorf("ingest %s: err=%v %s", p, isErr, out)
		}
		if out, isErr := mcpCall(t, c, "ocr", map[string]any{"path": p}); !isErr || !strings.Contains(out, "upload") {
			t.Errorf("ocr %s: err=%v %s", p, isErr, out)
		}
	}
}

func TestMCPHTTP_RootIsTheIndexesWithNoProject(t *testing.T) {
	srv, admin := mcpTestDaemon(t)
	c, err := mcpSession(t, srv.URL+"/mcp/root", admin)
	if err != nil {
		t.Fatal(err)
	}
	out, isErr := mcpCall(t, c, "search", map[string]any{"query": "walrus"})
	if isErr || !strings.Contains(out, "legacy") || strings.Contains(out, "other") {
		t.Errorf("search all on root, as admin: err=%v %s", isErr, out)
	}
	if out, _ := mcpCall(t, c, "search", map[string]any{"query": "walrus", "index": "other__secret"}); strings.Contains(out, "walrus") {
		t.Errorf("root reached a project index: %s", out)
	}
	if out, _ := mcpCall(t, c, "search", map[string]any{"query": "walrus", "index": "*"}); strings.Contains(out, "walrus") {
		t.Errorf("root wildcard: %s", out)
	}
	if out, _ := mcpCall(t, c, "list_indexes", nil); !strings.Contains(out, "legacy") || strings.Contains(out, "secret") {
		t.Errorf("list_indexes: %s", out)
	}
}

func TestProjectKeys_Rules(t *testing.T) {
	srv, admin := mcpTestDaemon(t)
	for _, c := range []struct {
		name   string
		create bool
		want   int
	}{
		{"root", true, http.StatusBadRequest},
		{"a__b", true, http.StatusBadRequest},
		{"other", true, http.StatusConflict}, // has indexes already
		{"nobody", false, http.StatusNotFound},
		{"acme", true, http.StatusOK},
		{"acme", true, http.StatusConflict}, // has a key
		{"acme", false, http.StatusOK},
	} {
		if code, _ := mintProject(t, srv, admin, c.name, c.create); code != c.want {
			t.Errorf("project %q create=%v: %d, want %d", c.name, c.create, code, c.want)
		}
	}
	_, key := mintProject(t, srv, admin, "bee", true)
	if code, _ := mintProject(t, srv, key, "bee", false); code != http.StatusForbidden {
		t.Errorf("a project key minted a key: %d", code)
	}
}

func TestResolveProject_RootIsReserved(t *testing.T) {
	if _, err := resolveProject("root", func() raglit.Home { return raglit.Home(t.TempDir()) }); err == nil {
		t.Error("--project root was accepted")
	}
}

func TestMCPHTTP_CreateUploadForgetDrop(t *testing.T) {
	// Starting the MCP test daemon and driving a create/upload/drop
	// lifecycle over the wire is slow under parallel landing load even
	// though it is fast idle.
	p := testlong.Declare(t, "starts an MCP test daemon and drives a create/upload/drop lifecycle", "phases")
	p.Total(4)
	srv, admin := mcpTestDaemon(t)
	_, key := mintProject(t, srv, admin, "acme", true)
	c, err := mcpSession(t, srv.URL+"/mcp/acme", key)
	if err != nil {
		t.Fatal(err)
	}
	p.Step(1)
	if out, isErr := mcpCall(t, c, "manage_project", map[string]any{"action": "create", "index": "notes", "hint": "RO means repair order.", "caption_profile": "docs"}); isErr {
		t.Fatalf("create: %s", out)
	}
	out, _ := mcpCall(t, c, "list_indexes", nil)
	if !strings.Contains(out, `"notes"`) {
		t.Errorf("created index not listed: %s", out)
	}
	p.Step(1)
	if out, isErr := mcpCall(t, c, "upload", map[string]any{"index": "notes", "name": "a/b.md", "text": "# B\nwalrus"}); isErr || !strings.Contains(out, "job_id") || !strings.Contains(out, `"index":"notes"`) {
		t.Errorf("upload: err=%v %s", isErr, out)
	}
	if out, isErr := mcpCall(t, c, "upload", map[string]any{"index": "../x", "name": "a.md", "text": "x"}); !isErr && strings.Contains(out, "other") {
		t.Errorf("upload escaped: %s", out)
	}
	if out, isErr := mcpCall(t, c, "upload", map[string]any{"index": "other:secret", "name": "a.md", "text": "x"}); !isErr {
		t.Errorf("uploaded into another project: %s", out)
	}
	p.Step(1)
	if out, isErr := mcpCall(t, c, "manage_project", map[string]any{"action": "drop", "index": "notes"}); !isErr {
		t.Errorf("drop without confirm: %s", out)
	}
	if out, isErr := mcpCall(t, c, "manage_project", map[string]any{"action": "drop", "index": "notes", "confirm": true}); isErr {
		t.Errorf("drop: %s", out)
	}
	if out, _ := mcpCall(t, c, "list_indexes", nil); strings.Contains(out, `"notes"`) {
		t.Errorf("dropped index still listed: %s", out)
	}
	p.Step(1)
}

// A key watches and ingests where it was granted and nowhere else, however the
// path is spelled.
func TestMCPHTTP_WatchNeedsARoot(t *testing.T) {
	srv, admin := mcpTestDaemon(t)
	granted, outside := t.TempDir(), t.TempDir()
	must(t, os.WriteFile(granted+"/a.md", []byte("# A\nwalrus"), 0o600))
	must(t, os.WriteFile(outside+"/x.md", []byte("# X\nsecret"), 0o600))
	must(t, os.Symlink(outside, granted+"/link"))
	_, key := mintProject(t, srv, admin, "acme", true, granted)
	c, err := mcpSession(t, srv.URL+"/mcp/acme", key)
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{outside, granted + "/link", granted + "/../" + strings.TrimPrefix(outside, "/")} {
		if out, isErr := mcpCall(t, c, "manage_project", map[string]any{"action": "watch", "dir": dir}); !isErr {
			t.Errorf("watched %s: %s", dir, out)
		}
	}
	if out, isErr := mcpCall(t, c, "ingest", map[string]any{"paths": []string{granted + "/link/x.md"}}); !isErr {
		t.Errorf("ingested through a link: %s", out)
	}
	if out, isErr := mcpCall(t, c, "ingest", map[string]any{"url": "http://169.254.169.254/"}); !isErr {
		t.Errorf("a key made the daemon fetch a URL: %s", out)
	}
	if out, isErr := mcpCall(t, c, "ingest", map[string]any{"paths": []string{granted + "/a.md"}}); isErr {
		t.Errorf("ingest under a root: %s", out)
	}
	if out, isErr := mcpCall(t, c, "manage_project", map[string]any{"action": "watch", "dir": granted}); isErr {
		t.Fatalf("watch: %s", out)
	}
	out, _ := mcpCall(t, c, "manage_project", map[string]any{"action": "watches"})
	if !strings.Contains(out, granted) || !strings.Contains(out, `"index":"default"`) {
		t.Errorf("watches: %s", out)
	}
	if out, isErr := mcpCall(t, c, "manage_project", map[string]any{"action": "unwatch", "dir": granted}); isErr {
		t.Errorf("unwatch: %s", out)
	}
	if out, _ := mcpCall(t, c, "manage_project", map[string]any{"action": "watches"}); strings.Contains(out, granted) {
		t.Errorf("still watched: %s", out)
	}
}

// A rotated key reaches what the old key made, and the old key stops.
// The scan runs with no key to check, so the directory itself is the limit.
func TestWatchDir_DoesNotFollowALinkOut(t *testing.T) {
	root := t.TempDir()
	reg, err := raglit.OpenScopedRegistry(root)
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	dir, outside := t.TempDir(), t.TempDir()
	must(t, os.WriteFile(dir+"/a.md", []byte("# A"), 0o600))
	must(t, os.WriteFile(outside+"/x.md", []byte("# X"), 0o600))
	must(t, os.Symlink(outside, dir+"/link"))
	must(t, os.Symlink(outside+"/x.md", dir+"/file-link.md"))
	if _, err := reg.Get("notes"); err != nil {
		t.Fatal(err)
	}
	if enq, _ := newWatcher(reg, root, 0).scanDir(dirWatch{Index: "notes", Dir: dir}); enq != 1 {
		t.Errorf("enqueued %d, want only a.md", enq)
	}
}

func TestProjectKey_RotationKeepsTheIndexes(t *testing.T) {
	srv, admin := mcpTestDaemon(t)
	_, first := mintProject(t, srv, admin, "acme", true)
	c, err := mcpSession(t, srv.URL+"/mcp/acme", first)
	if err != nil {
		t.Fatal(err)
	}
	if out, isErr := mcpCall(t, c, "manage_project", map[string]any{"action": "create", "index": "notes"}); isErr {
		t.Fatal(out)
	}
	_, second := mintProject(t, srv, admin, "acme", false)
	id := strings.Split(strings.TrimPrefix(first, "rk_"), "_")[0]
	if code, body := doAs(t, "POST", srv.URL+"/api/keys/revoke", admin, `{"id":"`+id+`"}`); code != http.StatusOK {
		t.Fatalf("revoke: %d %s", code, body)
	}
	if _, err := mcpSession(t, srv.URL+"/mcp/acme", first); err == nil {
		t.Error("a revoked key still opens the project")
	}
	c2, err := mcpSession(t, srv.URL+"/mcp/acme", second)
	if err != nil {
		t.Fatal(err)
	}
	if out, _ := mcpCall(t, c2, "list_indexes", nil); !strings.Contains(out, `"notes"`) {
		t.Errorf("the new key lost the index: %s", out)
	}
}

// `raglit mcp` hands its tools to a model; a lifecycle tool there reaches dun's
// model past the names dun disables.
func TestStdioTools_HaveNoLifecycleTools(t *testing.T) {
	s := server.NewMCPServer("t", "0")
	addRaglitTools(s, daemonToolHandlers("http://x", 8, "p", nil))
	for _, name := range []string{"upload", "manage_project"} {
		if s.GetTool(name) != nil {
			t.Errorf("stdio serves %s", name)
		}
	}
}

// With no project a stdio client reads and refuses writes, --manage or not.
func TestManageTools_NoProjectWritesNothing(t *testing.T) {
	s := server.NewMCPServer("t", "0")
	cv := clientView{cwd: "/somewhere"}
	addManageTools(s, "http://127.0.0.1:1", cv)
	if s.GetTool("upload") == nil || s.GetTool("manage_project") == nil {
		t.Fatal("tools missing")
	}
	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"name": "a.md", "text": "x", "action": "create"}
	for name, h := range map[string]server.ToolHandlerFunc{
		"upload": uploadHandler("http://127.0.0.1:1", cv), "manage_project": manageProjectHandler("http://127.0.0.1:1", cv),
	} {
		res, err := h(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		text := res.Content[0].(mcp.TextContent).Text
		if !res.IsError || !strings.Contains(text, "no project") {
			t.Errorf("%s with no project: %s", name, text)
		}
	}
}

// `vault close --destroy` has to mean it: the text must not survive in the
// pool, and a file another project also holds must survive for that project.
func TestDestroyProject_LeavesNothingOfItsOwn(t *testing.T) {
	d := newMCPDaemon(t)
	_, key := mintProject(t, d.srv, d.admin, "acme", true, t.TempDir())
	c, err := mcpSession(t, d.srv.URL+"/mcp/acme", key)
	if err != nil {
		t.Fatal(err)
	}
	if out, isErr := mcpCall(t, c, "manage_project", map[string]any{"action": "create", "index": "notes"}); isErr {
		t.Fatal(out)
	}
	seedPooled(t, d, "acme__notes", "onlyacme")
	seedPooled(t, d, "acme__notes", "shared")
	seedPooled(t, d, "other__secret", "shared")
	must(t, d.watch.AddDir("acme__notes", t.TempDir()))

	if out, isErr := mcpCall(t, c, "manage_project", map[string]any{"action": "destroy"}); !isErr {
		t.Errorf("destroy without confirm: %s", out)
	}
	out, isErr := mcpCall(t, c, "manage_project", map[string]any{"action": "destroy", "confirm": true})
	if isErr || !strings.Contains(out, `"pool_entries":1`) {
		t.Fatalf("destroy: %s", out)
	}
	if poolHas(t, d, "onlyacme") {
		t.Error("the project's own document stayed in the pool")
	}
	if _, err := os.Stat(d.pool.FileDir("onlyacme")); !os.IsNotExist(err) {
		t.Error("its page images stayed")
	}
	if !poolHas(t, d, "shared") {
		t.Error("another project's document left the pool")
	}
	if len(d.watch.Dirs()) != 0 {
		t.Errorf("watches left: %v", d.watch.Dirs())
	}
	for _, n := range d.reg.Names() {
		if strings.HasPrefix(n, "acme__") {
			t.Errorf("index left: %s", n)
		}
	}
	if _, err := mcpSession(t, d.srv.URL+"/mcp/acme", key); err == nil {
		t.Error("the destroyed project's key still works")
	}
	// The name is free again.
	if code, _ := mintProject(t, d.srv, d.admin, "acme", true); code != http.StatusOK {
		t.Errorf("recreate: %d", code)
	}
}

func TestDestroyProject_NeedsThatProjectOrTheAdmin(t *testing.T) {
	d := newMCPDaemon(t)
	_, a := mintProject(t, d.srv, d.admin, "aaa", true)
	mintProject(t, d.srv, d.admin, "bbb", true)
	if code, _ := doAs(t, "DELETE", d.srv.URL+"/api/projects?project=bbb", a, ""); code != http.StatusForbidden {
		t.Errorf("a key destroyed another project: %d", code)
	}
	if code, _ := doAs(t, "DELETE", d.srv.URL+"/api/projects?project=root", d.admin, ""); code != http.StatusBadRequest {
		t.Errorf("root: %d", code)
	}
	if code, _ := doAs(t, "DELETE", d.srv.URL+"/api/projects?project=bbb", d.admin, ""); code != http.StatusOK {
		t.Errorf("admin: %d", code)
	}
}

// A watch left behind would recreate the index on its next scan.
func TestDropIndex_StopsItsWatches(t *testing.T) {
	d := newMCPDaemon(t)
	dir := t.TempDir()
	_, key := mintProject(t, d.srv, d.admin, "acme", true, dir)
	must(t, os.WriteFile(dir+"/a.md", []byte("# A"), 0o600))
	c, err := mcpSession(t, d.srv.URL+"/mcp/acme", key)
	if err != nil {
		t.Fatal(err)
	}
	if out, isErr := mcpCall(t, c, "manage_project", map[string]any{"action": "watch", "index": "notes", "dir": dir}); isErr {
		t.Fatal(out)
	}
	if out, isErr := mcpCall(t, c, "manage_project", map[string]any{"action": "drop", "index": "notes", "confirm": true}); isErr {
		t.Fatal(out)
	}
	d.watch.scanAll()
	if out, _ := mcpCall(t, c, "list_indexes", nil); strings.Contains(out, `"notes"`) {
		t.Errorf("a dropped index came back: %s", out)
	}
}

// A revoked project stops reading the host, and comes back with a new key.
func TestWatch_StopsWithItsLastKey(t *testing.T) {
	d := newMCPDaemon(t)
	dir := t.TempDir()
	must(t, os.WriteFile(dir+"/a.md", []byte("# A"), 0o600))
	_, key := mintProject(t, d.srv, d.admin, "acme", true, dir)
	c, err := mcpSession(t, d.srv.URL+"/mcp/acme", key)
	if err != nil {
		t.Fatal(err)
	}
	if out, isErr := mcpCall(t, c, "manage_project", map[string]any{"action": "watch", "dir": dir}); isErr {
		t.Fatal(out)
	}
	id := strings.Split(strings.TrimPrefix(key, "rk_"), "_")[0]
	if code, body := doAs(t, "POST", d.srv.URL+"/api/keys/revoke", d.admin, `{"id":"`+id+`"}`); code != http.StatusOK {
		t.Fatalf("revoke: %d %s", code, body)
	}
	must(t, os.WriteFile(dir+"/b.md", []byte("# B"), 0o600))
	w := dirWatch{Index: "acme__default", Dir: dir}
	if enq, _ := d.watch.scanDir(w); enq != 0 {
		t.Errorf("scanned %d files with no key", enq)
	}
	if code, _ := mintProject(t, d.srv, d.admin, "acme", false, dir); code != http.StatusOK {
		t.Fatalf("recover: %d", code)
	}
	if enq, _ := d.watch.scanDir(w); enq == 0 {
		t.Error("a new key did not resume the watch")
	}
}

// A daemon search response with a corpus root: doc_id is the absolute path,
// rel is the root-relative one, two hits carry the same caveat, and the
// internal fields are set.
func trimTestDaemonSearch() []byte {
	const root = "/srv/corpus"
	return []byte(`{
		"$schema": "http://x/y.json",
		"hits": [
			{"index":"acme__notes","doc_id":"` + root + `/records/a.md","title":"A","page":2,
			 "score":0.91,"snippet":"the alpha text","caveat":"a model's description, not the record",
			 "trust":{"kind":"caption"},"rel":"records/a.md","root":"` + root + `",
			 "matched_terms":["alpha"],"query_terms":2},
			{"index":"acme__notes","doc_id":"` + root + `/records/b.md","title":"B","page":0,
			 "score":0.55,"snippet":"the beta text","caveat":"a model's description, not the record",
			 "rel":"records/b.md","root":"` + root + `","similarity":0.77,
			 "matched_terms":["beta"],"query_terms":1},
			{"index":"acme__notes","doc_id":"` + root + `/c.md","title":"C","page":0,
			 "score":0.4,"snippet":"plain text","rel":"c.md","root":"` + root + `",
			 "matched_terms":["plain"],"query_terms":1}
		],
		"searched":["acme__notes"]
	}`)
}

func trimTestHits(t *testing.T, out []byte) []map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("not JSON: %s", out)
	}
	rows, _ := m["hits"].([]any)
	hits := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		hits = append(hits, r.(map[string]any))
	}
	if len(hits) != 3 {
		t.Fatalf("want 3 hits, got %d: %s", len(hits), out)
	}
	return hits
}

// F56: the path appears relative to the index root, and the document's
// absolute path appears at most once in the whole response.
func TestTrimSearchHits_RelativeUnrepeatedPaths(t *testing.T) {
	out := trimSearchHits(trimTestDaemonSearch())
	hits := trimTestHits(t, out)
	if hits[0]["doc_id"] != "records/a.md" || hits[0]["rel"] != "records/a.md" {
		t.Errorf("paths not root-relative: doc_id=%v rel=%v", hits[0]["doc_id"], hits[0]["rel"])
	}
	if n := strings.Count(string(out), "/srv/corpus"); n > 1 {
		t.Errorf("the absolute root appears %d times in the response: %s", n, out)
	}
	if hits[0]["doc_id"] == hits[0]["rel"] && strings.Contains(string(out), "/srv/") {
		t.Errorf("the absolute path is still in the response: %s", out)
	}
}

// F56: the caveat text appears once per response, not once per hit.
func TestTrimSearchHits_CaveatOncePerResponse(t *testing.T) {
	out := trimSearchHits(trimTestDaemonSearch())
	if n := strings.Count(string(out), "a model's description, not the record"); n != 1 {
		t.Errorf("the caveat appears %d times, want 1: %s", n, out)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("not JSON: %s", out)
	}
	once, _ := m["caveats"].([]any)
	if len(once) != 1 || once[0].(string) != "a model's description, not the record" {
		t.Errorf("caveats = %v, want the one caveat", m["caveats"])
	}
	for i, h := range trimTestHits(t, out) {
		if _, ok := h["caveat"]; ok {
			t.Errorf("hit %d still carries a per-hit caveat: %v", i, h)
		}
	}
	// No caveats, no field: the list is not an empty token.
	out = trimSearchHits([]byte(`{"hits":[{"index":"i","doc_id":"x.md","title":"X","page":0,"score":1,"snippet":"s","rel":"x.md","root":"/r"}],"searched":["i"]}`))
	var m2 map[string]any
	if err := json.Unmarshal(out, &m2); err != nil {
		t.Fatal(err)
	}
	if _, ok := m2["caveats"]; ok {
		t.Errorf("caveats present with no caveats: %s", out)
	}
}

// F56: the internal fields are absent from the rendered hit.
func TestTrimSearchHits_InternalFieldsAbsent(t *testing.T) {
	out := trimSearchHits(trimTestDaemonSearch())
	for _, k := range []string{"score", "matched_terms", "query_terms", "trust", "root"} {
		if _, ok := trimTestHits(t, out)[0][k]; ok {
			t.Errorf("internal field %q is present: %s", k, out)
		}
	}
	if strings.Contains(string(out), "0.91") || strings.Contains(string(out), `"matched"`) {
		t.Errorf("an internal value leaked: %s", out)
	}
}

// F56: every stable field of the consumer hit contract survives the trim
// unrenamed, with its value intact, and a consumer of the trimmed response
// parses it unchanged.
func TestTrimSearchHits_StableFieldsSurvive(t *testing.T) {
	out := trimSearchHits([]byte(`{
		"hits": [{
			"index":"acme__notes","doc_id":"/srv/corpus/records/a.md","title":"A","page":2,
			"score":0.91,"snippet":"the alpha text","origin":"ocr",
			"similarity":0.81,"summary":"A page about alpha","rel":"records/a.md",
			"root":"/srv/corpus","trust":{"kind":"ocr"},"matched_terms":["alpha"],"query_terms":2
		}],
		"searched":["acme__notes"]
	}`))
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatal(err)
	}
	rows, _ := m["hits"].([]any)
	if len(rows) != 1 {
		t.Fatalf("want 1 hit, got %d: %s", len(rows), out)
	}
	h, _ := rows[0].(map[string]any)
	want := map[string]any{
		"index":      "acme__notes",
		"doc_id":     "records/a.md",
		"title":      "A",
		"page":       float64(2),
		"snippet":    "the alpha text",
		"rel":        "records/a.md",
		"origin":     "ocr",
		"similarity": float64(0.81),
		"summary":    "A page about alpha",
	}
	for k, v := range want {
		if h[k] != v {
			t.Errorf("stable field %q = %v, want %v", k, h[k], v)
		}
	}
}

// F42: trimSearchHits builds the convention's results next to hits, in
// lockstep and order, from the trimmed hits; hits stay present and
// ragnotify.ParseHits reads the response unchanged. The empty case carries
// an empty results list, not a missing one.
func TestMCPSearchCarriesResultsNextToHits(t *testing.T) {
	out := trimSearchHits(trimTestDaemonSearch())
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("not JSON: %s", out)
	}
	hits := trimTestHits(t, out) // also asserts 3 hits, paths relativised
	rows, _ := m["results"].([]any)
	if len(rows) != len(hits) {
		t.Fatalf("results=%d hits=%d, want lockstep: %s", len(rows), len(hits), out)
	}
	want := []struct{ id, title, path string }{
		{"acme__notes:records/a.md", "A", "records/a.md"},
		{"acme__notes:records/b.md", "B", "records/b.md"},
		{"acme__notes:c.md", "C", "c.md"},
	}
	for i, w := range want {
		r, _ := rows[i].(map[string]any)
		if r["id"] != w.id || r["title"] != w.title {
			t.Errorf("results[%d] id=%v title=%v, want %q %q", i, r["id"], r["title"], w.id, w.title)
		}
		u, err := url.Parse(r["url"].(string))
		if err != nil || u.Path != "/api/get-document" || u.Query().Get("index") != "acme__notes" || u.Query().Get("path") != w.path {
			t.Errorf("results[%d] url=%v, want /api/get-document?index=acme__notes&path=%s", i, r["url"], w.path)
		}
		md, _ := r["metadata"].(map[string]any)
		if md["index"] != "acme__notes" || md["doc_id"] != w.path {
			t.Errorf("results[%d] metadata=%v, want index acme__notes doc_id %s", i, r["metadata"], w.path)
		}
	}
	// Trust survives inside results metadata; caveats stay in the one
	// deduped top-level list, not repeated per result.
	if md, _ := rows[0].(map[string]any)["metadata"].(map[string]any); md["trust"] == nil {
		t.Errorf("results[0] metadata lost trust: %v", rows[0])
	}
	if c, _ := m["caveats"].([]any); len(c) != 1 {
		t.Errorf("caveats = %v, want the one deduped caveat", m["caveats"])
	}
	if strings.Contains(string(out), "/srv/corpus") {
		t.Errorf("absolute root leaked into results: %s", out)
	}
	parsed, err := ragnotify.ParseHits(string(out))
	if err != nil {
		t.Fatalf("ragnotify.ParseHits: %v\n%s", err, out)
	}
	if len(parsed) != 3 || parsed[0].DocID != "records/a.md" || parsed[0].Title != "A" {
		t.Fatalf("ParseHits lost hits: %+v", parsed)
	}
	// Empty: results is an empty list, alongside an empty hits list.
	var empty map[string]any
	if err := json.Unmarshal(trimSearchHits([]byte(`{"hits":[],"searched":["i"]}`)), &empty); err != nil {
		t.Fatal(err)
	}
	if rs, ok := empty["results"].([]any); !ok || len(rs) != 0 {
		t.Errorf("empty search results=%v, want []", empty["results"])
	}
	if hs, ok := empty["hits"].([]any); !ok || len(hs) != 0 {
		t.Errorf("empty search hits=%v, want []", empty["hits"])
	}
}

// docs/mcp-contract.md. dun and para read these; a failure here is a change to them.
func TestContract(t *testing.T) {
	d := newMCPDaemon(t)
	c, err := mcpSession(t, d.srv.URL+"/mcp/other", d.admin)
	if err != nil {
		t.Fatal(err)
	}
	object := func(s string) map[string]any {
		var m map[string]any
		if err := json.Unmarshal([]byte(s), &m); err != nil {
			t.Fatalf("not JSON: %s", s)
		}
		return m
	}
	has := func(what string, m map[string]any, keys ...string) {
		t.Helper()
		for _, k := range keys {
			if _, ok := m[k]; !ok {
				t.Errorf("%s lacks %q: %v", what, k, m)
			}
		}
	}
	out, _ := mcpCall(t, c, "search", map[string]any{"query": "walrus"})
	hits, _ := object(out)["hits"].([]any)
	if len(hits) == 0 {
		t.Fatalf("no hits: %s", out)
	}
	hit := hits[0].(map[string]any)
	has("hit", hit, "doc_id", "index", "title", "snippet", "rel", "page")
	for _, k := range []string{"score", "matched_terms", "query_terms"} {
		if _, ok := hit[k]; ok {
			t.Errorf("hit has internal field %q: %s", k, out)
		}
	}
	if hit["index"] != "secret" {
		t.Errorf("index not in the client's names: %v", hit["index"])
	}

	out, _ = mcpCall(t, c, "list_indexes", nil)
	rows, _ := object(out)["indexes"].([]any)
	if len(rows) == 0 {
		t.Fatalf("no indexes: %s", out)
	}
	has("index row", rows[0].(map[string]any), "name", "meaning")

	out, _ = mcpCall(t, c, "get_document", map[string]any{"path": hit["doc_id"], "max_chars": 2})
	has("document", object(out), "index", "path", "title", "pages", "text", "truncated")

	out, _ = mcpCall(t, c, "list_documents", nil)
	docs, _ := object(out)["documents"].([]any)
	if len(docs) == 0 {
		t.Fatalf("no documents: %s", out)
	}
	has("document row", docs[0].(map[string]any), "index", "path", "title")
}

// An index a project key created is in everyone's project list: the admin's
// as a readable index, another key's as metadata only, with counts and queue
// but no way in.
func TestListProjects_ProjectIndexIsListedAsMetadataToOthers(t *testing.T) {
	d := newMCPDaemon(t)
	mintProject(t, d.srv, d.admin, "acme", true)
	_, other := mintProject(t, d.srv, d.admin, "bbb", true)
	st, err := d.reg.Write(raglit.WithPrincipal(context.Background(), "project:acme"), "acme__notes")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Enqueue("file:///a.md", ""); err != nil {
		t.Fatal(err)
	}

	row := func(tok string) projectIndexRow {
		t.Helper()
		code, out := doAs(t, "GET", d.srv.URL+"/api/projects", tok, "")
		if code != http.StatusOK {
			t.Fatalf("GET /api/projects: %d %s", code, out)
		}
		var got struct{ Projects []projectRow }
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatal(err)
		}
		for _, p := range got.Projects {
			for _, i := range p.Indexes {
				if i.Name == "acme__notes" {
					return i
				}
			}
		}
		t.Fatalf("acme__notes is not listed: %s", out)
		return projectIndexRow{}
	}
	if r := row(d.admin); !r.Readable || r.Owner != "project:acme" || r.Pending != 1 || r.Bytes <= 0 {
		t.Errorf("admin's row: %+v", r)
	}
	if r := row(other); r.Readable || r.Owner != "project:acme" || r.Pending != 1 {
		t.Errorf("another key's row: %+v", r)
	}
	// The admin opens it; the same request from the other key does not.
	if code, out := doAs(t, "GET", d.srv.URL+"/api/documents?index=acme__notes", d.admin, ""); code != http.StatusOK {
		t.Errorf("admin listing the index's documents: %d %s", code, out)
	}
	if code, _ := doAs(t, "GET", d.srv.URL+"/api/documents?index=acme__notes", other, ""); code == http.StatusOK {
		t.Error("another key opened the index it may only see as metadata")
	}
}

// branch_list and branch_diff return local (un-namespaced) names and the
// fields their tool descriptions promise. Fails against the pre-fix code:
// branch_list dropped created_at/last_accessed_at/documents, and branch_diff
// leaked the acme__ prefix in name and parent.
func TestMCP_BranchToolsLocalNamesAndFields(t *testing.T) {
	d := newMCPDaemon(t)
	code, key := mintProject(t, d.srv, d.admin, "acme", true)
	if code != http.StatusOK || key == "" {
		t.Fatalf("create: %d", code)
	}
	ctx := raglit.WithPrincipal(context.Background(), "project:acme")
	st, err := d.reg.Write(ctx, "acme__default")
	if err != nil {
		t.Fatal(err)
	}
	must(t, st.Ingest(ctx, raglit.Document{Path: "file:///base.md", Title: "base",
		Fragments: []raglit.Fragment{{Text: "walrus base"}}}))
	if err := d.reg.ForkBranchAs(ctx, "acme__draft", "acme__default"); err != nil {
		t.Fatal(err)
	}
	bst, err := d.reg.Write(ctx, "acme__draft")
	if err != nil {
		t.Fatal(err)
	}
	must(t, bst.Ingest(ctx, raglit.Document{Path: "file:///branch.md", Title: "branch",
		Fragments: []raglit.Fragment{{Text: "walrus branch"}}}))

	c, err := mcpSession(t, d.srv.URL+"/mcp/acme", key)
	if err != nil {
		t.Fatal(err)
	}

	// branch_list: local names, all five advertised fields present.
	out, isErr := mcpCall(t, c, "branch_list", nil)
	if isErr {
		t.Fatalf("branch_list: %s", out)
	}
	var bl struct {
		Branches []map[string]any `json:"branches"`
	}
	if err := json.Unmarshal([]byte(out), &bl); err != nil {
		t.Fatalf("branch_list not JSON: %s", out)
	}
	if len(bl.Branches) != 1 {
		t.Fatalf("want 1 branch, got %d: %s", len(bl.Branches), out)
	}
	b := bl.Branches[0]
	if b["name"] != "draft" {
		t.Errorf("branch_list name not local: %v (want \"draft\")", b["name"])
	}
	if b["parent"] != "default" {
		t.Errorf("branch_list parent not local: %v (want \"default\")", b["parent"])
	}
	for _, k := range []string{"created_at", "last_accessed_at", "documents"} {
		if _, ok := b[k]; !ok {
			t.Errorf("branch_list missing %q: %s", k, out)
		}
	}

	// branch_diff: local names, non-empty changes for the document added on the branch.
	out, isErr = mcpCall(t, c, "branch_diff", map[string]any{"branch": "draft"})
	if isErr {
		t.Fatalf("branch_diff: %s", out)
	}
	var bd struct {
		Name    string           `json:"name"`
		Parent  string           `json:"parent"`
		Changes []map[string]any `json:"changes"`
	}
	if err := json.Unmarshal([]byte(out), &bd); err != nil {
		t.Fatalf("branch_diff not JSON: %s", out)
	}
	if bd.Name != "draft" {
		t.Errorf("branch_diff name not local: %q (want \"draft\")", bd.Name)
	}
	if bd.Parent != "default" {
		t.Errorf("branch_diff parent not local: %q (want \"default\")", bd.Parent)
	}
	if len(bd.Changes) == 0 {
		t.Errorf("branch_diff: no changes (want at least one for branch.md): %s", out)
	}
}

// An index with no branches returns an empty list, not an error.
func TestMCP_BranchListEmpty(t *testing.T) {
	d := newMCPDaemon(t)
	code, key := mintProject(t, d.srv, d.admin, "acme", true)
	if code != http.StatusOK || key == "" {
		t.Fatalf("create: %d", code)
	}
	c, err := mcpSession(t, d.srv.URL+"/mcp/acme", key)
	if err != nil {
		t.Fatal(err)
	}
	out, isErr := mcpCall(t, c, "branch_list", nil)
	if isErr {
		t.Fatalf("branch_list on an index with no branches: %s", out)
	}
	var bl struct {
		Branches []map[string]any `json:"branches"`
	}
	if err := json.Unmarshal([]byte(out), &bl); err != nil {
		t.Fatalf("not JSON: %s", out)
	}
	if len(bl.Branches) != 0 {
		t.Errorf("want empty list, got %d branches: %s", len(bl.Branches), out)
	}
}

// Calling the branch tools changes nothing: indexes, documents, hashes are identical before and after.
func TestMCP_BranchToolsChangeNothing(t *testing.T) {
	d := newMCPDaemon(t)
	code, key := mintProject(t, d.srv, d.admin, "acme", true)
	if code != http.StatusOK || key == "" {
		t.Fatalf("create: %d", code)
	}
	ctx := raglit.WithPrincipal(context.Background(), "project:acme")
	st, err := d.reg.Write(ctx, "acme__default")
	if err != nil {
		t.Fatal(err)
	}
	must(t, st.Ingest(ctx, raglit.Document{Path: "file:///a.md", Title: "a",
		Fragments: []raglit.Fragment{{Text: "alpha"}}}))
	if err := d.reg.ForkBranchAs(ctx, "acme__draft", "acme__default"); err != nil {
		t.Fatal(err)
	}
	bst, err := d.reg.Write(ctx, "acme__draft")
	if err != nil {
		t.Fatal(err)
	}
	must(t, bst.Ingest(ctx, raglit.Document{Path: "file:///b.md", Title: "b",
		Fragments: []raglit.Fragment{{Text: "beta"}}}))

	// Snapshot: index names and per-index document paths.
	paths := func(idx string) []string {
		t.Helper()
		s, err := d.reg.Get(idx)
		if err != nil {
			t.Fatal(err)
		}
		docs, err := s.Documents()
		if err != nil {
			t.Fatal(err)
		}
		var p []string
		for _, d := range docs {
			p = append(p, d.Path)
		}
		return p
	}
	before := map[string][]string{
		"acme__default": paths("acme__default"),
		"acme__draft":   paths("acme__draft"),
	}
	namesBefore := d.reg.Names()

	c, err := mcpSession(t, d.srv.URL+"/mcp/acme", key)
	if err != nil {
		t.Fatal(err)
	}
	// Exercise both tools.
	if _, isErr := mcpCall(t, c, "branch_list", nil); isErr {
		t.Fatal("branch_list")
	}
	if _, isErr := mcpCall(t, c, "branch_diff", map[string]any{"branch": "draft"}); isErr {
		t.Fatal("branch_diff")
	}

	// Compare.
	namesAfter := d.reg.Names()
	if len(namesBefore) != len(namesAfter) {
		t.Errorf("index count changed: %d -> %d", len(namesBefore), len(namesAfter))
	}
	for idx, bp := range before {
		ap := paths(idx)
		if len(bp) != len(ap) {
			t.Errorf("%s: document count changed %d -> %d", idx, len(bp), len(ap))
		}
		for i := range bp {
			if bp[i] != ap[i] {
				t.Errorf("%s: document %d changed %q -> %q", idx, i, bp[i], ap[i])
			}
		}
	}
}

// The read-surface tools keep their names, inputs, and output shape when the
// branch tools are added. This is the regression guard: if a refactor renames
// a tool, changes an input, or reshapes the output, this fails.
func TestMCP_ReadSurfaceUntouched(t *testing.T) {
	d := newMCPDaemon(t)
	c, err := mcpSession(t, d.srv.URL+"/mcp/other", d.admin)
	if err != nil {
		t.Fatal(err)
	}
	tools, err := c.ListTools(context.Background(), mcp.ListToolsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]mcp.Tool{}
	for _, tl := range tools.Tools {
		byName[tl.Name] = tl
	}

	// The read-surface tools must be present.
	for _, name := range []string{"search", "get_document", "list_documents", "list_indexes", "get_fields", "query_fields", "index_status", "ocr"} {
		if _, ok := byName[name]; !ok {
			t.Errorf("read-surface tool %q missing", name)
		}
	}

	// Key inputs are present on each tool.
	props := byName["search"].InputSchema.Properties
	for _, k := range []string{"query", "index", "limit"} {
		if _, ok := props[k]; !ok {
			t.Errorf("search missing input %q", k)
		}
	}
	docProps := byName["get_document"].InputSchema.Properties
	for _, k := range []string{"path", "index", "max_chars", "offset", "query"} {
		if _, ok := docProps[k]; !ok {
			t.Errorf("get_document missing input %q", k)
		}
	}

	// Output shape: search returns hits with the documented fields.
	out, _ := mcpCall(t, c, "search", map[string]any{"query": "walrus"})
	var s struct {
		Hits []map[string]any `json:"hits"`
	}
	if err := json.Unmarshal([]byte(out), &s); err != nil {
		t.Fatalf("search output not JSON: %s", out)
	}
	if len(s.Hits) == 0 {
		t.Fatalf("no hits: %s", out)
	}
	for _, k := range []string{"doc_id", "index", "title", "snippet"} {
		if _, ok := s.Hits[0][k]; !ok {
			t.Errorf("search hit missing %q: %s", k, out)
		}
	}
}

func TestMCP_QueryFields_ReturnsDocumentsWithFields(t *testing.T) {
	d := newMCPDaemon(t)
	// Seed fields on the other__secret index (served at /mcp/other).
	st, err := d.reg.Get("other__secret")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := st.SetDocType(raglit.DocType{
		Name: "work order", Description: "a garage repair order",
		Prompt: "The RO number is top right.",
		Schema: json.RawMessage(`{"type":"object","properties":{"order_number":{"type":"string"}},"required":["order_number"]}`),
	}); err != nil {
		t.Fatal(err)
	}
	docPath := "file:///other__secret.md"
	if err := st.SetDocumentIdentity(ctx, docPath, raglit.DocIdentity{
		Name: "Other doc", Summary: "A test document.",
		Kind: "commercial", Source: "machine", Model: "m", At: 1,
		DocType: "work order",
	}); err != nil {
		t.Fatal(err)
	}
	c, err := st.DocText(docPath, 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	dt, _ := st.DocTypeByName("work order")
	if err := st.SetDocumentFields(ctx, docPath, raglit.DocFields{
		Type: "work order", Source: "machine", Model: "m", At: 1,
		Fields:   json.RawMessage(`{"order_number":"RO-99999"}`),
		TypeHash: dt.Hash(), TextHash: raglit.IdentityTextHash(c.Text),
	}); err != nil {
		t.Fatal(err)
	}

	mc, err := mcpSession(t, d.srv.URL+"/mcp/other", d.admin)
	if err != nil {
		t.Fatal(err)
	}
	out, isErr := mcpCall(t, mc, "query_fields", map[string]any{
		"constraints": `[{"field":"order_number","op":"eq","value":"RO-99999"}]`,
		"index":       "secret",
	})
	if isErr {
		t.Fatalf("query_fields call failed: %s", out)
	}
	if !strings.Contains(out, "RO-99999") {
		t.Errorf("query_fields: %s", out)
	}
}

// TestMCP_CiteToolReturnsConfirmation: calling cite with a doc_id records the
// citation and returns a confirmation naming the doc_id.
func TestMCP_CiteToolReturnsConfirmation(t *testing.T) {
	d := newMCPDaemon(t)
	c, err := mcpSession(t, d.srv.URL+"/mcp/other", d.admin)
	if err != nil {
		t.Fatal(err)
	}
	docID := "file:///other__secret.md"
	out, isErr := mcpCall(t, c, "cite", map[string]any{"doc_id": docID, "index": "secret"})
	if isErr {
		t.Fatalf("cite: %s", out)
	}
	var r struct {
		Recorded bool   `json:"recorded"`
		DocID    string `json:"doc_id"`
	}
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		t.Fatalf("cite output not JSON: %s", out)
	}
	if !r.Recorded {
		t.Errorf("cite: recorded=false: %s", out)
	}
	if r.DocID != docID {
		t.Errorf("cite: doc_id = %q, want %q", r.DocID, docID)
	}
}

// TestMCP_CiteToolQualityLogCited: a citation recorded through the cite tool
// marks the hit "cited" (not "fetched" or "never_touched") in
// JoinFetchesToSearch, when the quality log is on.
func TestMCP_CiteToolQualityLogCited(t *testing.T) {
	d := newMCPDaemon(t)

	// Enable the quality log for the "other" project.
	home := raglit.Home(t.TempDir())
	if err := home.Ensure(); err != nil {
		t.Fatal(err)
	}
	cfg, _, _ := raglit.LoadConfig(home)
	cfg.Project = "other"
	cfg.QualityLog.On = true
	cfg.QualityLog.MaxBytes = 4096
	if err := raglit.SaveConfig(home, cfg); err != nil {
		t.Fatal(err)
	}
	if err := d.watch.Add(string(home)); err != nil {
		t.Fatal(err)
	}

	// Wire up the quality log registry so the daemon's search/cite hooks
	// can record events, as httpd.go does in production.
	d.watch.quality = newQualityLogRegistry()
	d.watch.quality.setHomeResolver(d.watch.ProjectHome)

	c, err := mcpSession(t, d.srv.URL+"/mcp/other", d.admin)
	if err != nil {
		t.Fatal(err)
	}

	// Search so a search event is recorded.
	out, isErr := mcpCall(t, c, "search", map[string]any{"query": "walrus", "session": "sess-cite"})
	if isErr {
		t.Fatalf("search: %s", out)
	}
	var s struct {
		Hits []struct {
			DocID string `json:"doc_id"`
		} `json:"hits"`
	}
	if err := json.Unmarshal([]byte(out), &s); err != nil {
		t.Fatalf("search output not JSON: %s", out)
	}
	if len(s.Hits) == 0 {
		t.Fatalf("no hits: %s", out)
	}
	docID := s.Hits[0].DocID

	// Cite the document.
	citeOut, isErr := mcpCall(t, c, "cite", map[string]any{"doc_id": docID, "index": "secret", "session": "sess-cite"})
	if isErr {
		t.Fatalf("cite: %s", citeOut)
	}

	// Read the quality log and resolve fates.
	data, err := os.ReadFile(home.QualityLogPath())
	if err != nil {
		t.Fatalf("quality log file: %v", err)
	}
	var events []raglit.QualityEvent
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var ev raglit.QualityEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("log line: %v: %s", err, line)
		}
		events = append(events, ev)
	}
	joins := raglit.JoinFetchesToSearch(events)
	if len(joins) == 0 {
		t.Fatal("no search joins")
	}
	cited := false
	for _, j := range joins {
		for _, h := range j.Hits {
			if h.DocID == docID {
				if h.Fate != "cited" {
					t.Errorf("hit %q fate = %q, want cited", docID, h.Fate)
				}
				cited = true
			}
		}
	}
	if !cited {
		t.Errorf("document %q not found in search joins", docID)
	}
}

// TestMCP_CiteToolWriteAnnotation: the cite tool carries an output schema and
// a write annotation (readOnlyHint: false), not read-only.
func TestMCP_CiteToolWriteAnnotation(t *testing.T) {
	d := newMCPDaemon(t)
	c, err := mcpSession(t, d.srv.URL+"/mcp/other", d.admin)
	if err != nil {
		t.Fatal(err)
	}
	tools, err := c.ListTools(context.Background(), mcp.ListToolsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var cite mcp.Tool
	found := false
	for _, tl := range tools.Tools {
		if tl.Name == "cite" {
			cite = tl
			found = true
			break
		}
	}
	if !found {
		t.Fatal("cite tool not found")
	}

	// Output schema is present and has properties.
	if cite.OutputSchema.Properties == nil {
		t.Error("cite tool output schema has no properties")
	}
	if _, ok := cite.OutputSchema.Properties["recorded"]; !ok {
		t.Errorf("cite tool output schema missing 'recorded': %v", cite.OutputSchema.Properties)
	}

	// Write annotation: readOnlyHint is false.
	if cite.Annotations.ReadOnlyHint == nil {
		t.Error("cite tool annotations have no readOnlyHint")
	} else if *cite.Annotations.ReadOnlyHint {
		t.Error("cite tool readOnlyHint is true, want false")
	}
}

// F42: fetch(id) from a search result returns the document read-only.
func TestMCPFetchReturnsDocumentReadOnly(t *testing.T) {
	d := newMCPDaemon(t)
	// Quality log on for "other": a fetch that wrote (like get_document
	// does) would append an event; fetch must leave the log byte-identical.
	home := raglit.Home(t.TempDir())
	if err := home.Ensure(); err != nil {
		t.Fatal(err)
	}
	cfg, _, _ := raglit.LoadConfig(home)
	cfg.Project = "other"
	cfg.QualityLog.On = true
	cfg.QualityLog.MaxBytes = 4096
	if err := raglit.SaveConfig(home, cfg); err != nil {
		t.Fatal(err)
	}
	if err := d.watch.Add(string(home)); err != nil {
		t.Fatal(err)
	}
	d.watch.quality = newQualityLogRegistry()
	d.watch.quality.setHomeResolver(d.watch.ProjectHome)

	c, err := mcpSession(t, d.srv.URL+"/mcp/other", d.admin)
	if err != nil {
		t.Fatal(err)
	}
	out, isErr := mcpCall(t, c, "search", map[string]any{"query": "walrus"})
	if isErr {
		t.Fatalf("search: %s", out)
	}
	var s struct {
		Results []struct {
			ID    string `json:"id"`
			Title string `json:"title"`
		} `json:"results"`
	}
	if err := json.Unmarshal([]byte(out), &s); err != nil || len(s.Results) == 0 {
		t.Fatalf("search results: err=%v out=%s", err, out)
	}
	namesBefore := append([]string(nil), d.reg.Names()...)
	logBefore, _ := os.ReadFile(home.QualityLogPath())

	fetched, isErr := mcpCall(t, c, "fetch", map[string]any{"id": s.Results[0].ID})
	if isErr {
		t.Fatalf("fetch: %s", fetched)
	}
	var f struct {
		ID       string `json:"id"`
		Title    string `json:"title"`
		Text     string `json:"text"`
		URL      string `json:"url"`
		Metadata struct {
			Index string `json:"index"`
			DocID string `json:"doc_id"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal([]byte(fetched), &f); err != nil {
		t.Fatalf("fetch output not JSON: %s", fetched)
	}
	if f.ID != s.Results[0].ID {
		t.Errorf("fetch id = %q, want search id %q", f.ID, s.Results[0].ID)
	}
	if f.Title != s.Results[0].Title || f.Title == "" {
		t.Errorf("fetch title = %q, want %q", f.Title, s.Results[0].Title)
	}
	if !strings.Contains(f.Text, "walrus other") {
		t.Errorf("fetch text = %q, want the document text", f.Text)
	}
	if !strings.Contains(f.URL, "/v1/vector_stores/") || !strings.Contains(f.URL, "fetch") {
		t.Errorf("fetch url = %q", f.URL)
	}
	if f.Metadata.Index != "secret" || f.Metadata.DocID != "file:///other__secret.md" {
		t.Errorf("fetch metadata = %+v", f.Metadata)
	}
	// No write: quality log unchanged and no index created by the fetch.
	logAfter, _ := os.ReadFile(home.QualityLogPath())
	if string(logBefore) != string(logAfter) {
		t.Errorf("fetch wrote to the quality log:\nbefore %q\nafter  %q", logBefore, logAfter)
	}
	if got := d.reg.Names(); strings.Join(got, ",") != strings.Join(namesBefore, ",") {
		t.Errorf("fetch changed indexes: before %v after %v", namesBefore, got)
	}
	// Absence: an unknown id errors and creates nothing.
	if _, isErr := mcpCall(t, c, "fetch", map[string]any{"id": "secret:no-such-doc.md"}); !isErr {
		t.Error("fetch of unknown id was not an error")
	}
	if _, isErr := mcpCall(t, c, "fetch", map[string]any{"id": "ghost__nope:file:///x.md"}); !isErr {
		t.Error("fetch of unknown index was not an error")
	}
	if got := d.reg.Names(); strings.Join(got, ",") != strings.Join(namesBefore, ",") {
		t.Errorf("failed fetch changed indexes: before %v after %v", namesBefore, got)
	}
}
