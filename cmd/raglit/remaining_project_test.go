package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/iodesystems/raglit"
	"github.com/iodesystems/raglit/internal/testlong"
)

// ingestInto ingests one document with the given number of fragments into
// the named index of reg, creating the index on first use.
func ingestInto(t *testing.T, reg *raglit.Registry, name, path string, frags int) {
	t.Helper()
	st, err := reg.Get(name)
	if err != nil {
		t.Fatal(err)
	}
	fs := make([]raglit.Fragment, frags)
	for i := range fs {
		fs[i] = raglit.Fragment{Text: "fragment " + path}
	}
	if err := st.Ingest(context.Background(), raglit.Document{Path: path, Fragments: fs}); err != nil {
		t.Fatal(err)
	}
}

func hasIndex(reg *raglit.Registry, name string) bool {
	for _, n := range reg.Names() {
		if n == name {
			return true
		}
	}
	return false
}

func wantHuma400(t *testing.T, what string, err error) {
	t.Helper()
	if err == nil {
		t.Errorf("%s: want 400, got nil", what)
		return
	}
	var model *huma.ErrorModel
	if !errors.As(err, &model) || model.Status != http.StatusBadRequest {
		t.Errorf("%s: error %v is not a huma 400", what, err)
	}
}

// TestNotesUploadLifecycleHonorProject is the composition proof for the
// remaining index-taking handlers: with project= set, each answers about
// P__I, never the plain I — notes (read/write/delete), upload, index
// create, dir watches, the attest sweep, and the reembed-impact count.
func TestNotesUploadLifecycleHonorProject(t *testing.T) {
	// Two registries and six handler phases are slow under parallel
	// landing load even though the test is fast idle.
	p := testlong.Declare(t, "opens two registries and drives notes, upload, create, dir-watch, attest and reembed handlers under project=", "phases")
	p.Total(6)
	ctx := context.Background()
	reg, err := raglit.OpenScopedRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reg.Close() })
	proj := projectFixtureDir(t, "MyProj")
	ingestInto(t, reg, "default", "/doc.md", 1)
	ingestInto(t, reg, "myproj__default", "/doc.md", 1)

	// Notes: a note added through project= lands only in the namespaced
	// index, and the same resolution reads and deletes it there.
	added, err := addNoteOp(reg)(ctx, &addNoteIn{Project: proj, Index: "default", Path: "/doc.md",
		Body: struct {
			Body   string `json:"body" required:"true" doc:"the note"`
			Author string `json:"author,omitempty" doc:"who is saying this"`
			Page   int    `json:"page,omitempty" doc:"page this note is about; omit for the whole document"`
		}{Body: "ns-note"}})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := listNotesOp(reg)(ctx, &notesIn{Project: proj, Index: "default", Path: "/doc.md"}); err != nil || len(got.Body.Notes) != 1 || got.Body.Notes[0].Body != "ns-note" {
		t.Errorf("project list notes = %+v, err %v; want the ns-note", got, err)
	}
	if got, err := listNotesOp(reg)(ctx, &notesIn{Index: "default", Path: "/doc.md"}); err != nil || len(got.Body.Notes) != 0 {
		t.Errorf("plain list notes = %+v, err %v; want no notes in the plain index", got, err)
	}
	if _, err := deleteNoteOp(reg)(ctx, &deleteNoteIn{Project: proj, Index: "default", ID: added.Body.ID}); err != nil {
		t.Fatal(err)
	}
	if got, err := listNotesOp(reg)(ctx, &notesIn{Project: proj, Index: "default", Path: "/doc.md"}); err != nil || len(got.Body.Notes) != 0 {
		t.Errorf("after project delete, notes = %+v, err %v; want none", got, err)
	}
	// Unresolvable project is a 400, not a fall-through to the plain index.
	_, err = addNoteOp(reg)(ctx, &addNoteIn{Project: filepath.Join(t.TempDir(), "nope"), Index: "default", Path: "/doc.md",
		Body: struct {
			Body   string `json:"body" required:"true" doc:"the note"`
			Author string `json:"author,omitempty" doc:"who is saying this"`
			Page   int    `json:"page,omitempty" doc:"page this note is about; omit for the whole document"`
		}{Body: "bad"}})
	wantHuma400(t, "add note unresolvable project", err)
	p.Step(1)

	// Upload: the returned index is the namespaced one.
	up, err := uploadOp(reg)(ctx, &uploadIn{Project: proj, Index: "default",
		Body: struct {
			Name     string            `json:"name" required:"true" doc:"relative, slash-separated name; the document's identity in this index"`
			Text     string            `json:"text,omitempty" doc:"document content as text"`
			Data     string            `json:"data,omitempty" doc:"document content, base64"`
			Title    string            `json:"title,omitempty"`
			Identity *suppliedIdentity `json:"identity,omitempty"`
		}{Name: "up.md", Text: "hello"}})
	if err != nil {
		t.Fatal(err)
	}
	if up.Body.Index != "myproj__default" {
		t.Errorf("upload index = %q, want myproj__default", up.Body.Index)
	}
	p.Step(1)

	// Create: project= makes myproj__code, not code.
	if _, err := createIndexOp(reg)(ctx, &createIndexIn{Project: proj, Index: "code"}); err != nil {
		t.Fatal(err)
	}
	if !hasIndex(reg, "myproj__code") || hasIndex(reg, "code") {
		t.Errorf("names after create with project: want myproj__code only, got %v", reg.Names())
	}
	p.Step(1)

	// Dir watches: add through project= records the namespaced index, the
	// list scopes by project, and removal through project= clears it.
	w := newWatcher(reg, t.TempDir(), time.Minute)
	dir := t.TempDir()
	if _, err := addDirWatchOp(reg, w)(ctx, &addDirWatchIn{Project: proj, Index: "default",
		Body: struct {
			Dir string `json:"dir" required:"true" doc:"absolute directory on the daemon's host"`
		}{Dir: dir}}); err != nil {
		t.Fatal(err)
	}
	if _, err := addDirWatchOp(reg, w)(ctx, &addDirWatchIn{Index: "default",
		Body: struct {
			Dir string `json:"dir" required:"true" doc:"absolute directory on the daemon's host"`
		}{Dir: t.TempDir()}}); err != nil {
		t.Fatal(err)
	}
	gotW, err := listDirWatchesOp(reg, w)(ctx, &dirWatchesIn{Project: proj})
	if err != nil {
		t.Fatal(err)
	}
	if len(gotW.Body.Watches) != 1 || gotW.Body.Watches[0].Index != "myproj__default" {
		t.Errorf("project watch list = %+v, want only myproj__default", gotW.Body.Watches)
	}
	if _, err := removeDirWatchOp(reg, w)(ctx, &removeDirWatchIn{Project: proj, Index: "default", Dir: dir}); err != nil {
		t.Fatal(err)
	}
	if gotW, err := listDirWatchesOp(reg, w)(ctx, &dirWatchesIn{Project: proj, Index: "default"}); err != nil || len(gotW.Body.Watches) != 0 {
		t.Errorf("after project remove, watch list = %+v, err %v; want none", gotW, err)
	}
	p.Step(1)

	// Attest sweep: project= sweeps only the namespaced index's documents.
	writeDoc := func(name string) string {
		d := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(d, []byte("# sweep me\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return d
	}
	nsDoc, plainDoc := writeDoc("nsdoc.md"), writeDoc("plaindoc.md")
	ingestInto(t, reg, "myproj__default", nsDoc, 1)
	ingestInto(t, reg, "default", plainDoc, 1)
	res, err := attestWriteReadingsOp(reg)(ctx, &attestSweepIn{Project: proj, Index: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Body.Wrote != 1 {
		t.Errorf("project sweep wrote %d, want 1 (namespaced only)", res.Body.Wrote)
	}
	if _, err := os.Stat(nsDoc + ".reading.json"); err != nil {
		t.Errorf("namespaced sweep sidecar missing: %v", err)
	}
	if _, err := os.Stat(plainDoc + ".reading.json"); !os.IsNotExist(err) {
		t.Errorf("plain document was swept under project=: stat err %v", err)
	}
	_, err = attestWriteReadingsOp(reg)(ctx, &attestSweepIn{Project: filepath.Join(t.TempDir(), "nope"), Index: "default"})
	wantHuma400(t, "attest sweep unresolvable project", err)
	p.Step(1)

	// Reembed impact: project= counts only the project's indexes, in a
	// fresh registry so fragment counts are exact.
	reg2, err := raglit.OpenScopedRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reg2.Close() })
	ingestInto(t, reg2, "myproj__default", "/ns.md", 2)
	ingestInto(t, reg2, "default", "/plain.md", 1)
	for _, name := range []string{"myproj__default", "default"} {
		st, err := reg2.Get(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.SyncEmbedModel("old-model", 0); err != nil {
			t.Fatal(err)
		}
	}
	impact, err := reembedImpactOp(reg2)(ctx, &reembedImpactIn{Project: proj, EmbedModel: "new-model"})
	if err != nil {
		t.Fatal(err)
	}
	if impact.Body.Indexes != 1 || impact.Body.Fragments != 2 {
		t.Errorf("project reembed impact = %+d/%d, want 1 index / 2 fragments", impact.Body.Indexes, impact.Body.Fragments)
	}
	_, err = reembedImpactOp(reg2)(ctx, &reembedImpactIn{Project: filepath.Join(t.TempDir(), "nope"), EmbedModel: "new-model"})
	wantHuma400(t, "reembed impact unresolvable project", err)
	p.Step(1)
}

// TestRemainingHandlersNoProjectUnchanged proves the absence case for the
// same handlers: with no project= parameter each answers exactly as it
// does today, about the plain index.
func TestRemainingHandlersNoProjectUnchanged(t *testing.T) {
	ctx := context.Background()
	reg, err := raglit.OpenScopedRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reg.Close() })
	ingestInto(t, reg, "default", "/doc.md", 1)

	if _, err := addNoteOp(reg)(ctx, &addNoteIn{Index: "default", Path: "/doc.md",
		Body: struct {
			Body   string `json:"body" required:"true" doc:"the note"`
			Author string `json:"author,omitempty" doc:"who is saying this"`
			Page   int    `json:"page,omitempty" doc:"page this note is about; omit for the whole document"`
		}{Body: "plain-note"}}); err != nil {
		t.Fatal(err)
	}
	got, err := listNotesOp(reg)(ctx, &notesIn{Index: "default", Path: "/doc.md"})
	if err != nil || len(got.Body.Notes) != 1 || got.Body.Notes[0].Body != "plain-note" {
		t.Errorf("no-project list notes = %+v, err %v; want the plain-note", got, err)
	}

	up, err := uploadOp(reg)(ctx, &uploadIn{Index: "default",
		Body: struct {
			Name     string            `json:"name" required:"true" doc:"relative, slash-separated name; the document's identity in this index"`
			Text     string            `json:"text,omitempty" doc:"document content as text"`
			Data     string            `json:"data,omitempty" doc:"document content, base64"`
			Title    string            `json:"title,omitempty"`
			Identity *suppliedIdentity `json:"identity,omitempty"`
		}{Name: "plain.md", Text: "hello"}})
	if err != nil {
		t.Fatal(err)
	}
	if up.Body.Index != "default" {
		t.Errorf("no-project upload index = %q, want default", up.Body.Index)
	}
	up2, err := uploadOp(reg)(ctx, &uploadIn{
		Body: struct {
			Name     string            `json:"name" required:"true" doc:"relative, slash-separated name; the document's identity in this index"`
			Text     string            `json:"text,omitempty" doc:"document content as text"`
			Data     string            `json:"data,omitempty" doc:"document content, base64"`
			Title    string            `json:"title,omitempty"`
			Identity *suppliedIdentity `json:"identity,omitempty"`
		}{Name: "empty.md", Text: "hello"}})
	if err != nil {
		t.Fatal(err)
	}
	if up2.Body.Index != "default" {
		t.Errorf("no-project empty-index upload index = %q, want default", up2.Body.Index)
	}

	if _, err := createIndexOp(reg)(ctx, &createIndexIn{Index: "code"}); err != nil {
		t.Fatal(err)
	}
	if !hasIndex(reg, "code") {
		t.Errorf("no-project create: names = %v, want code", reg.Names())
	}

	w := newWatcher(reg, t.TempDir(), time.Minute)
	dir := t.TempDir()
	if _, err := addDirWatchOp(reg, w)(ctx, &addDirWatchIn{Index: "default",
		Body: struct {
			Dir string `json:"dir" required:"true" doc:"absolute directory on the daemon's host"`
		}{Dir: dir}}); err != nil {
		t.Fatal(err)
	}
	gotW, err := listDirWatchesOp(reg, w)(ctx, &dirWatchesIn{Index: "default"})
	if err != nil || len(gotW.Body.Watches) != 1 || gotW.Body.Watches[0].Index != "default" {
		t.Errorf("no-project watch list = %+v, err %v; want the plain default watch", gotW, err)
	}
	if _, err := removeDirWatchOp(reg, w)(ctx, &removeDirWatchIn{Index: "default", Dir: dir}); err != nil {
		t.Fatal(err)
	}

	plainDoc := filepath.Join(t.TempDir(), "plaindoc.md")
	if err := os.WriteFile(plainDoc, []byte("# sweep me\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ingestInto(t, reg, "default", plainDoc, 1)
	res, err := attestWriteReadingsOp(reg)(ctx, &attestSweepIn{Index: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Body.Wrote != 1 {
		t.Errorf("no-project sweep wrote %d, want 1", res.Body.Wrote)
	}

	// Reembed impact with no project counts every index, as before.
	reg2, err := raglit.OpenScopedRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reg2.Close() })
	ingestInto(t, reg2, "myproj__default", "/ns.md", 2)
	ingestInto(t, reg2, "default", "/plain.md", 1)
	for _, name := range []string{"myproj__default", "default"} {
		st, err := reg2.Get(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.SyncEmbedModel("old-model", 0); err != nil {
			t.Fatal(err)
		}
	}
	impact, err := reembedImpactOp(reg2)(ctx, &reembedImpactIn{EmbedModel: "new-model"})
	if err != nil {
		t.Fatal(err)
	}
	if impact.Body.Indexes != 2 || impact.Body.Fragments != 3 {
		t.Errorf("no-project reembed impact = %d/%d, want 2 indexes / 3 fragments", impact.Body.Indexes, impact.Body.Fragments)
	}
}
