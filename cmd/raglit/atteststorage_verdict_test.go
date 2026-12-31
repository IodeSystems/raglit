package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	flag "github.com/spf13/pflag"

	"github.com/iodesystems/raglit"
	"github.com/iodesystems/raglit/attest"
)

// storageVerdictServer is storageWorkbenchServer with the store and the
// attachment's indexed (absolute) path exposed, so the test can read the
// projection the verdict writes.
func storageVerdictServer(t *testing.T) (*httptest.Server, *raglit.Store, string, string) {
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
	return srv, st, attDoc, filepath.ToSlash(storageAsset)
}

func TestStorageVerdictProjectsIntoAttestedDocs(t *testing.T) {
	srv, st, attDoc, storageAsset := storageVerdictServer(t)

	// Absence case: before any ruling the storage doc is in neither
	// projection nor the F25 coverage count, and the corpus doc is too.
	before, err := st.AttestedDocs()
	if err != nil {
		t.Fatal(err)
	}
	if before[attDoc] != 0 || before[storagePrefix+storageAsset] != 0 {
		t.Fatalf("AttestedDocs before ruling = %v, want no storage entry", before)
	}
	if cov, err := st.CoverageFor(""); err != nil || cov.Attested != 0 {
		t.Fatalf("CoverageFor before ruling = %+v, %v; want Attested 0", cov, err)
	}

	// Open the storage doc in its workbench and rule on its first unit.
	var state struct {
		Units []struct {
			Unit struct {
				ID string `json:"id"`
			} `json:"unit"`
		} `json:"units"`
	}
	if code, b := getStatus(t, srv.URL+"/api/attest/default/storage/state?asset="+url.QueryEscape(storageAsset)); code != http.StatusOK {
		t.Fatalf("storage state: %d %s", code, clip(b, 300))
	} else if err := json.Unmarshal([]byte(b), &state); err != nil || len(state.Units) == 0 {
		t.Fatalf("storage state units: %v %s", err, clip(b, 300))
	}
	unit := state.Units[0].Unit.ID
	payload, _ := json.Marshal(map[string]any{
		"asset": storageAsset, "unit": unit, "kind": "confirmed", "by": "reviewer",
	})
	resp, err := http.Post(srv.URL+"/api/attest/default/storage/verdict", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("storage verdict: %d, want 200", resp.StatusCode)
	}

	// The verdict is recorded on the document: AttestedDocs carries it
	// under both the indexed path the coverage query joins on and the
	// @-spelled display path, and the F25 count now includes it.
	after, err := st.AttestedDocs()
	if err != nil {
		t.Fatal(err)
	}
	if after[attDoc] != 1 {
		t.Fatalf("AttestedDocs[%q] = %d, want 1 (all: %v)", attDoc, after[attDoc], after)
	}
	if after[storagePrefix+storageAsset] != 1 {
		t.Fatalf("AttestedDocs[@%s] = %d, want 1 (all: %v)", storageAsset, after[storagePrefix+storageAsset], after)
	}
	if cov, err := st.CoverageFor(""); err != nil || cov.Attested != 1 || cov.Total != 2 {
		t.Fatalf("CoverageFor after ruling = %+v, %v; want Total 2, Attested 1", cov, err)
	}
	// The projection must not leak onto the corpus document.
	for k, n := range after {
		if k != attDoc && k != storagePrefix+storageAsset && n != 0 {
			t.Errorf("unexpected AttestedDocs entry %q=%d", k, n)
		}
	}
}
