package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	flag "github.com/spf13/pflag"

	"github.com/iodesystems/raglit"
	"github.com/iodesystems/raglit/attest"
)

// storageWorkbenchServer: scoped index "default" with one corpus .md and one
// attachment .md in the index storage home, both on disk with readings, so
// both mounts have something to serve. Returns server, corpus asset
// (root-relative), storage asset (storage-home-relative).
func storageWorkbenchServer(t *testing.T) (*httptest.Server, string, string) {
	t.Helper()
	reg, err := raglit.OpenScopedRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	st, err := reg.Get("default")
	if err != nil {
		t.Fatal(err)
	}
	corpus := filepath.Join(t.TempDir(), "case")
	corpusDoc := filepath.Join(corpus, "records", "survey.md")
	if err := os.MkdirAll(filepath.Dir(corpusDoc), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(corpusDoc, []byte("the hillcrest survey monument\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	attDir := st.AttachmentDirFor(filepath.Join(corpus, "mail.eml"))
	if err := os.MkdirAll(attDir, 0o755); err != nil {
		t.Fatal(err)
	}
	attDoc := filepath.Join(attDir, "p01-01-order.md")
	if err := os.WriteFile(attDoc, []byte("order on reconsideration\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, d := range []raglit.Document{
		{Path: corpusDoc, Title: "survey.md", Fragments: []raglit.Fragment{{Text: "the hillcrest survey monument"}}},
		{Path: attDoc, Title: "p01-01-order.md", Fragments: []raglit.Fragment{{Text: "order on reconsideration"}}},
	} {
		if err := st.Ingest(context.Background(), d); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{corpusDoc, attDoc} {
		rd, _, err := readingFor(p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := attest.WriteReading(p, rd); err != nil {
			t.Fatal(err)
		}
	}
	// The storage asset is what StorageRel spells, relative to the home.
	storageAsset, ok := st.StorageRel(attDoc)
	if !ok {
		t.Fatalf("attachment %q is not in storage", attDoc)
	}
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	lf := addLLMFlags(fs)
	_ = fs.Parse(nil)
	lf.resolve(raglit.Home(t.TempDir()))
	h, err := buildGatHandler(reg, lf, raglit.Home(t.TempDir()), 8, nil, raglit.GCPolicy{}, nil, ingestFragParams{})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(func() { srv.Close(); reg.Close() })
	return srv, "survey.md", filepath.ToSlash(storageAsset)
}

func attestAssets(t *testing.T, u string) []string {
	t.Helper()
	code, b := getStatus(t, u)
	if code != http.StatusOK {
		t.Fatalf("GET %s: %d %s", u, code, clip(b, 300))
	}
	var out struct {
		Assets []struct {
			Asset string `json:"asset"`
		} `json:"assets"`
	}
	if err := json.Unmarshal([]byte(b), &out); err != nil {
		t.Fatalf("decode %s: %v (%s)", u, err, clip(b, 300))
	}
	var names []string
	for _, a := range out.Assets {
		names = append(names, a.Asset)
	}
	return names
}

func TestStorageDocOpensInWorkbench(t *testing.T) {
	srv, _, storageAsset := storageWorkbenchServer(t)
	if !strings.HasPrefix(storageAsset, "attachments/") {
		t.Fatalf("storage asset = %q, want attachments/...", storageAsset)
	}
	if code, b := getStatus(t, srv.URL+"/attest/default/storage"); code != http.StatusOK || !strings.Contains(strings.ToLower(b), "<!doctype html") {
		t.Fatalf("storage workbench UI: %d %s", code, clip(b, 200))
	}
	if got := attestAssets(t, srv.URL+"/api/attest/default/storage/assets"); len(got) != 1 || got[0] != storageAsset {
		t.Fatalf("storage assets = %v, want [%q]", got, storageAsset)
	}
	// Same surface as corpus: state returns the units' text, source the bytes.
	code, b := getStatus(t, srv.URL+"/api/attest/default/storage/state?asset="+url.QueryEscape(storageAsset))
	if code != http.StatusOK || !strings.Contains(b, "reconsideration") {
		t.Fatalf("storage state: %d %s", code, clip(b, 300))
	}
	code, b = getStatus(t, srv.URL+"/api/attest/default/storage/source?asset="+url.QueryEscape(storageAsset))
	if code != http.StatusOK || !strings.Contains(b, "reconsideration") {
		t.Fatalf("storage source: %d %s", code, clip(b, 200))
	}
	// A storage asset is not reachable through the corpus mount.
	if code, _ := getStatus(t, srv.URL+"/api/attest/default/state?asset="+url.QueryEscape(storageAsset)); code == http.StatusOK {
		t.Fatal("storage asset opened through corpus mount")
	}
}

func TestPerIndexStorageRootKeepsCorpusBoundaryIntact(t *testing.T) {
	srv, corpusAsset, storageAsset := storageWorkbenchServer(t)
	// Corpus listing is only corpus; storage listing is only storage.
	if got := attestAssets(t, srv.URL+"/api/attest/default/assets"); len(got) != 1 || got[0] != corpusAsset {
		t.Fatalf("corpus assets = %v, want [%q]", got, corpusAsset)
	}
	if got := attestAssets(t, srv.URL+"/api/attest/default/storage/assets"); len(got) != 1 || got[0] != storageAsset {
		t.Fatalf("storage assets = %v, want [%q]", got, storageAsset)
	}
	// Neither root serves the other's asset, in state or in bytes.
	for _, u := range []string{
		"/api/attest/default/state?asset=" + url.QueryEscape(storageAsset),
		"/api/attest/default/source?asset=" + url.QueryEscape(storageAsset),
		"/api/attest/default/storage/state?asset=" + url.QueryEscape(corpusAsset),
		"/api/attest/default/storage/source?asset=" + url.QueryEscape(corpusAsset),
	} {
		if code, _ := getStatus(t, srv.URL+u); code == http.StatusOK {
			t.Errorf("%s: %d, want non-200 (cross-root access)", u, code)
		}
	}
	if code, b := getStatus(t, srv.URL+"/api/attest/default/state?asset="+url.QueryEscape(corpusAsset)); code != http.StatusOK || !strings.Contains(b, "hillcrest") {
		t.Fatalf("corpus state: %d %s", code, clip(b, 300))
	}
	if code, b := getStatus(t, srv.URL+"/api/attest/default/storage/state?asset="+url.QueryEscape(storageAsset)); code != http.StatusOK || !strings.Contains(b, "reconsideration") {
		t.Fatalf("storage state: %d %s", code, clip(b, 300))
	}
}

func TestCorpusDocumentsUnchangedWithStorageWorkbench(t *testing.T) {
	srv, corpusAsset, _ := storageWorkbenchServer(t)
	// Corpus UI, listing, state and source behave as before the second mount.
	if code, b := getStatus(t, srv.URL+"/attest/default"); code != http.StatusOK || !strings.Contains(strings.ToLower(b), "<!doctype html") {
		t.Fatalf("corpus UI: %d %s", code, clip(b, 200))
	}
	if got := attestAssets(t, srv.URL+"/api/attest/default/assets"); len(got) != 1 || got[0] != corpusAsset {
		t.Fatalf("corpus assets = %v, want [%q]", got, corpusAsset)
	}
	code, b := getStatus(t, srv.URL+"/api/attest/default/source?asset="+url.QueryEscape(corpusAsset))
	if code != http.StatusOK || !strings.Contains(b, "hillcrest") {
		t.Fatalf("corpus source: %d %s", code, clip(b, 200))
	}
	// doc-detail still spells corpus docs root-relative with the corpus asset.
	var det struct {
		Path, Asset, Root string
	}
	_ = json.Unmarshal([]byte(httpGet(t, srv.URL+"/api/doc-detail?index=default&path="+url.QueryEscape(corpusAsset))), &det)
	if det.Path != corpusAsset || det.Asset != corpusAsset {
		t.Fatalf("doc-detail corpus = %+v", det)
	}
}

// An upload-only index: the sole document was ingested under its file://
// identity (UploadURL), as the upload API does. On code that gated on
// StorageRel without stripping file://, storageRoot found no storage
// document (no mount at all) and Candidates dropped the upload.
func TestStorageUploadDocOpensInWorkbench(t *testing.T) {
	reg, err := raglit.OpenScopedRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	st, err := reg.Get("default")
	if err != nil {
		t.Fatal(err)
	}
	up, err := st.SaveUpload("notes/uploaded.md", []byte("the uploaded narwhal memorandum\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Ingest(context.Background(), raglit.Document{
		Path: raglit.UploadURL(up), Title: "uploaded.md",
		Fragments: []raglit.Fragment{{Text: "the uploaded narwhal memorandum"}},
	}); err != nil {
		t.Fatal(err)
	}
	rd, _, err := readingFor(up)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := attest.WriteReading(up, rd); err != nil {
		t.Fatal(err)
	}
	uploadAsset, ok := st.StorageRel(up)
	if !ok || !strings.HasPrefix(uploadAsset, "uploads/") {
		t.Fatalf("upload StorageRel = %q, %v; want uploads/...", uploadAsset, ok)
	}
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	lf := addLLMFlags(fs)
	_ = fs.Parse(nil)
	lf.resolve(raglit.Home(t.TempDir()))
	h, err := buildGatHandler(reg, lf, raglit.Home(t.TempDir()), 8, nil, raglit.GCPolicy{}, nil, ingestFragParams{})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(func() { srv.Close(); reg.Close() })

	if code, b := getStatus(t, srv.URL+"/attest/default/storage"); code != http.StatusOK || !strings.Contains(strings.ToLower(b), "<!doctype html") {
		t.Fatalf("upload-only storage workbench UI: %d %s", code, clip(b, 200))
	}
	if got := attestAssets(t, srv.URL+"/api/attest/default/storage/assets"); len(got) != 1 || got[0] != filepath.ToSlash(uploadAsset) {
		t.Fatalf("upload storage assets = %v, want [%q]", got, uploadAsset)
	}
	code, b := getStatus(t, srv.URL+"/api/attest/default/storage/state?asset="+url.QueryEscape(filepath.ToSlash(uploadAsset)))
	if code != http.StatusOK || !strings.Contains(b, "narwhal") {
		t.Fatalf("upload storage state: %d %s", code, clip(b, 300))
	}
	code, b = getStatus(t, srv.URL+"/api/attest/default/storage/source?asset="+url.QueryEscape(filepath.ToSlash(uploadAsset)))
	if code != http.StatusOK || !strings.Contains(b, "narwhal") {
		t.Fatalf("upload storage source: %d %s", code, clip(b, 200))
	}
	// No corpus root exists for an upload-only index, so the corpus mount
	// must not serve the upload.
	if code, _ := getStatus(t, srv.URL+"/api/attest/default/state?asset="+url.QueryEscape(filepath.ToSlash(uploadAsset))); code == http.StatusOK {
		t.Fatal("upload opened through corpus mount")
	}
}

func doSourceRequest(t *testing.T, method, u string, rangeHeader string) (int, http.Header, string) {
	t.Helper()
	req, err := http.NewRequest(method, u, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rangeHeader != "" {
		req.Header.Set("Range", rangeHeader)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, string(b)
}

func TestWorkbenchSourceHEADMatchesGET(t *testing.T) {
	srv, corpusAsset, storageAsset := storageWorkbenchServer(t)
	mounts := []struct {
		name   string
		source string
		want   string
	}{
		{"corpus", srv.URL + "/api/attest/default/source?asset=" + url.QueryEscape(corpusAsset), "hillcrest"},
		{"storage", srv.URL + "/api/attest/default/storage/source?asset=" + url.QueryEscape(storageAsset), "reconsideration"},
	}
	for _, m := range mounts {
		t.Run(m.name, func(t *testing.T) {
			code, getHeader, body := doSourceRequest(t, http.MethodGet, m.source, "")
			if code != http.StatusOK {
				t.Fatalf("GET: %d, want 200", code)
			}
			if !strings.Contains(body, m.want) {
				t.Fatalf("GET body %q, want %q", body, m.want)
			}
			code, headHeader, headBody := doSourceRequest(t, http.MethodHead, m.source, "")
			if code != http.StatusOK {
				t.Fatalf("HEAD: %d, want 200", code)
			}
			if headBody != "" {
				t.Fatalf("HEAD body %q, want empty", headBody)
			}
			if got, want := headHeader.Get("Content-Type"), getHeader.Get("Content-Type"); got != want {
				t.Errorf("HEAD Content-Type %q, want GET's %q", got, want)
			}
			if got, want := headHeader.Get("Content-Length"), getHeader.Get("Content-Length"); got != want {
				t.Errorf("HEAD Content-Length %q, want GET's %q", got, want)
			}
			if headHeader.Get("Content-Length") == "" {
				t.Error("HEAD Content-Length missing")
			}
			code, rangeHeader, rangeBody := doSourceRequest(t, http.MethodGet, m.source, "bytes=0-4")
			if code != http.StatusPartialContent {
				t.Fatalf("GET with Range: %d, want 206", code)
			}
			if len(rangeBody) != 5 {
				t.Fatalf("GET with Range body %q, want 5 bytes", rangeBody)
			}
			code, rangeHeadHeader, rangeHeadBody := doSourceRequest(t, http.MethodHead, m.source, "bytes=0-4")
			if code != http.StatusPartialContent {
				t.Fatalf("HEAD with Range: %d, want 206", code)
			}
			if rangeHeadBody != "" {
				t.Fatalf("HEAD with Range body %q, want empty", rangeHeadBody)
			}
			if got, want := rangeHeadHeader.Get("Content-Type"), rangeHeader.Get("Content-Type"); got != want {
				t.Errorf("HEAD with Range Content-Type %q, want GET's %q", got, want)
			}
			if got, want := rangeHeadHeader.Get("Content-Length"), rangeHeader.Get("Content-Length"); got != want {
				t.Errorf("HEAD with Range Content-Length %q, want GET's %q", got, want)
			}
		})
	}
}
