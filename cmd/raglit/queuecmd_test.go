package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iodesystems/raglit"
	flag "github.com/spf13/pflag"
)

// With no project to resolve, `raglit status` must SHOW what exists rather than
// only naming a config file to edit. The indexes the daemon holds, and where they
// live on disk, were otherwise undiscoverable from the command whose entire job
// is reporting state.
func TestStatusWithoutAProjectListsTheIndexes(t *testing.T) {
	root := t.TempDir()
	t.Setenv("RAGLIT_ROOT", root)
	for _, name := range []string{"ardley-v-brannock__default", "raglit__code"} {
		if err := os.MkdirAll(filepath.Join(root, "indexes", name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	out := captureStdout(t, func() {
		if err := printIndexDirectory(nil); err != nil {
			t.Fatal(err)
		}
	})
	for _, want := range []string{
		"not in a project",
		"ardley-v-brannock__default",
		"raglit__code",
		filepath.Join(root, "indexes"), // the PATH, which is the undiscoverable part
		"--project",                    // and how to act on one
	} {
		if !strings.Contains(out, want) {
			t.Errorf("status output is missing %q\n--- got ---\n%s", want, out)
		}
	}
}

// An empty root says so, and points at the command that creates one, instead of
// printing an empty table.
func TestStatusWithNoIndexesSaysSo(t *testing.T) {
	root := t.TempDir()
	t.Setenv("RAGLIT_ROOT", root)
	out := captureStdout(t, func() {
		if err := printIndexDirectory(nil); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(out, "no indexes") || !strings.Contains(out, "raglit init") {
		t.Errorf("an empty root should say so and name the fix:\n%s", out)
	}
}

// With no daemon to ask, an index's counts are "?" rather than 0: zero is a
// claim about the index, "?" is a claim about our access to it. No command
// opens an index file to count it (USER 2026-10-30: always a daemon).
func TestIndexCountsWithNoDaemonAreUnknownNotZero(t *testing.T) {
	root := t.TempDir()
	t.Setenv("RAGLIT_ROOT", root)
	if err := os.MkdirAll(filepath.Join(root, "indexes", "p__docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	out := captureStdout(t, func() {
		if err := printIndexDirectory(nil); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(out, "p__docs") || !strings.Contains(out, "?") {
		t.Errorf("want p__docs listed with ? counts:\n%s", out)
	}
}

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	fn()
	w.Close()
	os.Stdout = old
	buf := make([]byte, 1<<16)
	n, _ := r.Read(buf)
	return string(buf[:n])
}

// strategyHome writes a home whose project default is "flat" (150 DPI) and
// whose "survey" strategy renders at 350 DPI; records chooses survey,
// correspondence chooses nothing. No vision/embed model is configured, so
// buildWorker takes the TesseractOnly path and no endpoint is probed.
const strategyHomeConfig = `{
  "project": "t",
  "ocr": {
    "cheap_engine": "tesseract",
    "strategy": "flat",
    "strategies": {
      "flat": {"render": {"base_dpi": 150}},
      "survey": {"render": {"base_dpi": 350, "max_dpi": 900}}
    }
  },
  "indexes": {
    "records": {"ocr_strategy": "survey"},
    "correspondence": {}
  }
}`

func strategyHome(t *testing.T, raw string) raglit.Home {
	t.Helper()
	home := raglit.Home(t.TempDir())
	if err := home.Ensure(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(home.ConfigPath(), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	return home
}

func buildWorkerFor(t *testing.T, home raglit.Home, index string) *raglit.Worker {
	t.Helper()
	store, err := raglit.OpenIndex(home, index)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	lf := addLLMFlags(fs)
	lf.resolve(home)
	return buildWorker(store, lf, home, nil)
}

func TestBuildWorkerUsesPerIndexOCRStrategy(t *testing.T) {
	w := buildWorkerFor(t, strategyHome(t, strategyHomeConfig), "records")
	if w.OCR == nil {
		t.Fatal("no OCR for records")
	}
	if w.OCR.Strategy != "survey" {
		t.Errorf("OCR.Strategy = %q, want survey", w.OCR.Strategy)
	}
	if w.OCR.Render.BaseDPI != 350 || w.OCR.Render.MaxDPI != 900 {
		t.Errorf("OCR.Render = %+v, want survey's 350/900", w.OCR.Render)
	}
}

func TestBuildWorkerKeepsProjectDefaultOCRStrategy(t *testing.T) {
	w := buildWorkerFor(t, strategyHome(t, strategyHomeConfig), "correspondence")
	if w.OCR == nil {
		t.Fatal("no OCR for correspondence")
	}
	if w.OCR.Strategy != "flat" {
		t.Errorf("OCR.Strategy = %q, want project default flat", w.OCR.Strategy)
	}
	if w.OCR.Render.BaseDPI != 150 {
		t.Errorf("OCR.Render = %+v, want flat's 150", w.OCR.Render)
	}
}

func TestBuildWorkerResolvesMixedIndexesIndependently(t *testing.T) {
	home := strategyHome(t, strategyHomeConfig)
	records := buildWorkerFor(t, home, "records")
	correspondence := buildWorkerFor(t, home, "correspondence")
	// Rebuild records after correspondence: building one index must not
	// change what another resolves to (no shared mutable resolution).
	again := buildWorkerFor(t, home, "records")
	for name, w := range map[string]*raglit.Worker{"records": records, "correspondence": correspondence, "records again": again} {
		if w.OCR == nil {
			t.Fatalf("%s: no OCR", name)
		}
	}
	if records.OCR.Strategy != "survey" || records.OCR.Render.BaseDPI != 350 {
		t.Errorf("records = %q %+v, want survey 350", records.OCR.Strategy, records.OCR.Render)
	}
	if correspondence.OCR.Strategy != "flat" || correspondence.OCR.Render.BaseDPI != 150 {
		t.Errorf("correspondence = %q %+v, want flat 150", correspondence.OCR.Strategy, correspondence.OCR.Render)
	}
	if again.OCR.Strategy != "survey" || again.OCR.Render.BaseDPI != 350 {
		t.Errorf("records again = %q %+v, want survey 350", again.OCR.Strategy, again.OCR.Render)
	}

	// Absence: no strategy named anywhere resolves to "" and the zero
	// Render policy, not to a neighbour's choice.
	plain := strategyHome(t, `{"project":"t","ocr":{"cheap_engine":"tesseract"},"indexes":{"records":{}}}`)
	w := buildWorkerFor(t, plain, "records")
	if w.OCR == nil {
		t.Fatal("no OCR with no strategy named")
	}
	if w.OCR.Strategy != "" || w.OCR.Render != (raglit.RenderPolicy{}) {
		t.Errorf("OCR = %q %+v, want empty strategy and zero Render", w.OCR.Strategy, w.OCR.Render)
	}
}
