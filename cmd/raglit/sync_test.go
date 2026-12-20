package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/iodesystems/raglit"
)

// POST /api/sync runs IndexTree per configured root: it queues, counts, and
// removes the documents of files that are gone.
func TestSyncAPI_CountsAndRemoves(t *testing.T) {
	d := newMCPDaemon(t)
	proj := t.TempDir()
	home := filepath.Join(proj, ".raglit")
	docs := filepath.Join(proj, "docs")
	must(t, os.MkdirAll(docs, 0o755))
	must(t, os.WriteFile(filepath.Join(docs, "a.md"), []byte("alpha"), 0o644))
	must(t, os.WriteFile(filepath.Join(docs, "b.md"), []byte("bravo"), 0o644))
	must(t, os.WriteFile(filepath.Join(docs, "c.txt"), []byte("not included"), 0o644))
	must(t, raglit.SaveConfig(raglit.Home(home), raglit.Config{
		Project: "proj",
		Indexes: map[string]raglit.IndexConfig{"docs": {Roots: []raglit.Root{{Path: "./docs", Include: []string{"*.md"}}}}},
	}))
	sync := func() syncIndex {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"home": home, "project": "proj"})
		code, out := doAs(t, "POST", d.srv.URL+"/api/sync", d.admin, string(body))
		if code != http.StatusOK {
			t.Fatalf("sync: %d %s", code, out)
		}
		var r syncResult
		must(t, json.Unmarshal([]byte(out), &r))
		if len(r.Indexes) != 1 || r.Indexes[0].Index != "docs" {
			t.Fatalf("sync result %s", out)
		}
		return r.Indexes[0]
	}
	if r := sync(); r.Queued != 2 || r.Removed != 0 {
		t.Fatalf("first sync %+v", r)
	}
	// Index b.md as a document, then delete its file.
	st, err := d.reg.Get("proj__docs")
	if err != nil {
		t.Fatal(err)
	}
	must(t, st.Ingest(t.Context(), raglit.Document{Path: filepath.Join(docs, "b.md"), Title: "b", Fragments: []raglit.Fragment{{Text: "bravo"}}}))
	must(t, os.Remove(filepath.Join(docs, "b.md")))
	if r := sync(); r.Removed != 1 {
		t.Fatalf("sync after delete %+v", r)
	}
	if code, out := doAs(t, "POST", d.srv.URL+"/api/sync", "", `{"home":"`+home+`","project":"proj"}`); code == http.StatusOK {
		t.Errorf("anonymous sync allowed: %s", out)
	}
}

// Two roots of one index that overlap, each with its own include, do not
// remove each other's documents.
func TestSyncAPI_OverlappingRoots(t *testing.T) {
	d := newMCPDaemon(t)
	proj := t.TempDir()
	home := filepath.Join(proj, ".raglit")
	docs := filepath.Join(proj, "docs")
	must(t, os.MkdirAll(docs, 0o755))
	must(t, os.WriteFile(filepath.Join(proj, "a.md"), []byte("alpha"), 0o644))
	must(t, os.WriteFile(filepath.Join(docs, "x.txt"), []byte("xray"), 0o644))
	must(t, raglit.SaveConfig(raglit.Home(home), raglit.Config{
		Project: "proj",
		Indexes: map[string]raglit.IndexConfig{"docs": {Roots: []raglit.Root{
			{Path: ".", Include: []string{"*.md"}},
			{Path: "./docs", Include: []string{"*.txt"}},
		}}},
	}))
	st, err := d.reg.Get("proj__docs")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(proj, "a.md"), filepath.Join(docs, "x.txt")} {
		b, _ := os.ReadFile(p)
		must(t, st.Ingest(t.Context(), raglit.Document{Path: p, Title: filepath.Base(p), Fragments: []raglit.Fragment{{Text: string(b)}}}))
	}
	body, _ := json.Marshal(map[string]any{"home": home, "project": "proj"})
	code, out := doAs(t, "POST", d.srv.URL+"/api/sync", d.admin, string(body))
	if code != http.StatusOK {
		t.Fatalf("sync: %d %s", code, out)
	}
	var r syncResult
	must(t, json.Unmarshal([]byte(out), &r))
	if len(r.Indexes) != 1 || r.Indexes[0].Removed != 0 {
		t.Fatalf("sync removed documents of an overlapping root: %s", out)
	}
	if paths, _ := st.DocumentPaths(); !slices.Contains(paths, filepath.Join(docs, "x.txt")) {
		t.Fatalf("docs/x.txt removed by the root '.' pass; documents %v", paths)
	}
	// A file gone from the inner root is still removed (by that root).
	must(t, os.Remove(filepath.Join(docs, "x.txt")))
	code, out = doAs(t, "POST", d.srv.URL+"/api/sync", d.admin, string(body))
	must(t, json.Unmarshal([]byte(out), &r))
	if code != http.StatusOK || r.Indexes[0].Removed != 1 {
		t.Fatalf("sync after delete: %d %s", code, out)
	}
}

// `raglit sync` honours an indexes block end to end against a live daemon:
// the dry run selects only what include/ignore allow, the first real run
// queues those files, and a second real run counts them current — which
// only happens if IndexTree's state persisted in the daemon's store, not
// just in the first run's output. The fixture is a plain directory (no git
// init), so PlanSources walks it deterministically.
func TestSync_HonoursIndexesBlock(t *testing.T) {
	base, reg, _ := testDaemon(t)
	proj := t.TempDir()
	home := filepath.Join(proj, ".raglit")
	must(t, os.MkdirAll(home, 0o755))
	must(t, os.WriteFile(filepath.Join(home, "config.json"), []byte(`{
  "project": "t",
  "indexes": {
    "code": {
      "roots": ["."],
      "include": ["*.go", "*.md"],
      "ignore": ["*_test.go"]
    }
  }
}`), 0o600))
	for name, body := range map[string]string{
		"main.go":      "package main\n",
		"README.md":    "# fixture\n",
		"main_test.go": "package main\n",
		"notes.txt":    "not included\n",
	} {
		must(t, os.WriteFile(filepath.Join(proj, name), []byte(body), 0o644))
	}
	// testDaemon's --home is an empty directory; point the command at the
	// fixture home instead, keeping its --daemon and --project.
	flags := []string{"--daemon", base, "--project", testProject, "--home", home}
	run := func(t *testing.T, extra ...string) string {
		t.Helper()
		var err error
		out := captureStdout(t, func() { err = runSync(append(append([]string{}, flags...), extra...)) })
		if err != nil {
			t.Fatalf("runSync %v: %v\noutput:\n%s", extra, err, out)
		}
		return out
	}

	dry := run(t, "--dry-run")
	for _, want := range []string{`index "code": 2 file(s)`, "main.go", "README.md"} {
		if !strings.Contains(dry, want) {
			t.Errorf("dry run missing %q\n--- got ---\n%s", want, dry)
		}
	}
	for _, notWant := range []string{"main_test.go", "notes.txt"} {
		if strings.Contains(dry, notWant) {
			t.Errorf("dry run listed excluded %q\n--- got ---\n%s", notWant, dry)
		}
	}

	first := run(t)
	for _, want := range []string{`index "code": queued 2, current 0, removed 0`,
		"queued 2 file(s), removed 0 document(s) across 1 index(es)"} {
		if !strings.Contains(first, want) {
			t.Errorf("first sync missing %q\n--- got ---\n%s", want, first)
		}
	}

	// Queued is not ingested: "current" needs a stored document hash, so
	// drain the queue the daemon just filled before syncing again.
	drainAll(t, reg)

	second := run(t)
	for _, want := range []string{`index "code": queued 0, current 2, removed 0`,
		"queued 0 file(s), removed 0 document(s) across 1 index(es)"} {
		if !strings.Contains(second, want) {
			t.Errorf("second sync missing %q (state did not persist in the daemon store?)\n--- got ---\n%s", want, second)
		}
	}
}

// A config with no indexes block is refused before any daemon contact.
func TestSync_NoIndexesRefused(t *testing.T) {
	proj := t.TempDir()
	home := filepath.Join(proj, ".raglit")
	must(t, os.MkdirAll(home, 0o755))
	must(t, os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"project": "t"}`+"\n"), 0o600))
	err := runSync([]string{"--home", home})
	if err == nil || !strings.Contains(err.Error(), `config has no "indexes"`) {
		t.Fatalf("runSync without indexes: err = %v, want config has no \"indexes\"", err)
	}
}
