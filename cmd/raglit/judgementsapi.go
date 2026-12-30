package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/iodesystems/raglit"
)

// Serving rulings over the daemon, so nothing has to read raglit's files.
//
// kgraph needs to know that two documents are copies, or that one version
// supersedes another. It was reading relations.jsonl directly, and that coupling
// broke the moment the storage changed: raglit moved to a database projected
// from an audit trail, kgraph carried on reading a file nobody writes any more,
// and it would have gone on reporting stale rulings with no error anywhere.
//
// So raglit answers questions about its own data and no consumer parses its
// storage. The daemon stays STATELESS about judgements: the caller names the
// project directory, because a judgement store lives beside the documents and
// the caller — kgraph, whose root IS that directory — already knows where that
// is. Recording it daemon-side would be a second place for it to be wrong.
//
// Mostly read-only. The rulings that WRITE — a page correction, a withdrawal —
// are here rather than in the CLI for the reason storeroute.go gives: they touch
// the index, the daemon is its single writer, and a CLI doing it locally on a
// daemon-routed project writes a different index from the one search reads.
// Ordering is preserved where it matters: trail first, index second, so a
// process that dies between leaves a recorded decision to re-apply rather than
// an applied one nobody recorded.

type relationsIn struct {
	// Project is the directory holding judgements.db — the project root, not the
	// index home.
	Project string `query:"project" required:"true" doc:"project directory holding the judgement store"`
	// Doc, when given, narrows to rulings involving that document path.
	Doc string `query:"doc" doc:"only rulings involving this document path"`
}

type relationOut struct {
	A          string  `json:"a"`
	B          string  `json:"b"`
	Kind       string  `json:"kind"`
	Supersedes string  `json:"supersedes,omitempty"`
	Note       string  `json:"note,omitempty"`
	By         string  `json:"by,omitempty"`
	At         string  `json:"at,omitempty"`
	Relation   string  `json:"relation,omitempty"`
	Coverage   float64 `json:"coverage,omitempty"`
}

type relationsOut struct {
	Body struct {
		Relations []relationOut `json:"relations"`
	}
}

func openProjectJudgements(project string) (*raglit.JudgementStore, error) {
	if project == "" {
		return nil, fmt.Errorf("project directory is required")
	}
	return raglit.OpenJudgements(raglit.AuditPath(project))
}

// listRelationsFor guards listRelationsOp: the project directory is a path on the daemon host.
func listRelationsFor(reg *raglit.Registry) func(context.Context, *relationsIn) (*relationsOut, error) {
	return func(ctx context.Context, in *relationsIn) (*relationsOut, error) {
		if err := requireAdmin(ctx, reg); err != nil {
			return nil, err
		}
		return listRelationsOp(ctx, in)
	}
}

func listRelationsOp(_ context.Context, in *relationsIn) (*relationsOut, error) {
	js, err := openProjectJudgements(in.Project)
	if err != nil {
		return nil, huma.Error400BadRequest("open judgements", err)
	}
	defer js.Close()

	var marks []raglit.Mark
	if in.Doc != "" {
		marks, err = js.RelationsFor(in.Doc)
	} else {
		marks, err = js.Relations()
	}
	if err != nil {
		return nil, huma.Error500InternalServerError("read relations", err)
	}
	out := &relationsOut{}
	out.Body.Relations = make([]relationOut, 0, len(marks))
	for _, m := range marks {
		out.Body.Relations = append(out.Body.Relations, relationOut{
			A: m.A, B: m.B, Kind: string(m.Kind), Supersedes: m.Supersedes,
			Note: m.Note, By: m.By, At: m.At,
			Relation: string(m.Relation), Coverage: m.Coverage,
		})
	}
	return out, nil
}

type slicesIn struct {
	Project string `query:"project" required:"true" doc:"project directory holding the judgement store"`
	Parent  string `query:"parent" doc:"only slices of this bundle"`
}

type sliceOut struct {
	ID     string `json:"id"`
	Parent string `json:"parent"`
	From   int    `json:"from"`
	To     int    `json:"to"`
	Title  string `json:"title,omitempty"`
	Note   string `json:"note,omitempty"`
	By     string `json:"by,omitempty"`
	At     string `json:"at,omitempty"`
}

type slicesOut struct {
	Body struct {
		Slices []sliceOut `json:"slices"`
	}
}

// listSlicesFor guards listSlicesOp: the project directory is a path on the daemon host.
func listSlicesFor(reg *raglit.Registry) func(context.Context, *slicesIn) (*slicesOut, error) {
	return func(ctx context.Context, in *slicesIn) (*slicesOut, error) {
		if err := requireAdmin(ctx, reg); err != nil {
			return nil, err
		}
		return listSlicesOp(ctx, in)
	}
}

func listSlicesOp(_ context.Context, in *slicesIn) (*slicesOut, error) {
	js, err := openProjectJudgements(in.Project)
	if err != nil {
		return nil, huma.Error400BadRequest("open judgements", err)
	}
	defer js.Close()

	var sls []raglit.Slice
	if in.Parent != "" {
		sls, err = js.SlicesOf(in.Parent)
	} else {
		sls, err = js.Slices()
	}
	if err != nil {
		return nil, huma.Error500InternalServerError("read slices", err)
	}
	out := &slicesOut{}
	out.Body.Slices = make([]sliceOut, 0, len(sls))
	for _, s := range sls {
		out.Body.Slices = append(out.Body.Slices, sliceOut{
			ID: s.ID, Parent: s.Parent, From: s.From, To: s.To,
			Title: s.Title, Note: s.Note, By: s.By, At: s.At,
		})
	}
	return out, nil
}

// Materializing slices, daemon-side.
//
// The child of a slice is a document in the INDEX, and the daemon owns the
// index. A client cannot build one itself without opening the index file
// directly, which is the second writer the whole daemon arrangement exists to
// prevent — and on a project-local checkout it silently writes to a DIFFERENT
// index from the one search reads, so the child is built and then invisible.
//
// So the client declares (that is a judgement, and it goes through the audit
// trail) and asks the daemon to build. One writer, one index, and a child that
// search can actually find.

type materializeIn struct {
	Project string `query:"project" required:"true" doc:"project directory holding the judgement store"`
	Index   string `query:"index" doc:"index name (default: the default index)"`
	ID      string `query:"id" doc:"only this slice; default rebuilds every slice in the project"`
}

type materializeOut struct {
	Body struct {
		Built  int      `json:"built"`
		Pages  int      `json:"pages"`
		Failed []string `json:"failed,omitempty"`
	}
}

func materializeSlicesOp(reg *raglit.Registry) func(context.Context, *materializeIn) (*materializeOut, error) {
	return func(ctx context.Context, in *materializeIn) (*materializeOut, error) {
		if err := requireAdmin(ctx, reg); err != nil {
			return nil, err
		}
		js, err := openProjectJudgements(in.Project)
		if err != nil {
			return nil, huma.Error400BadRequest("open judgements", err)
		}
		defer js.Close()

		st, err := writeIdx(ctx, reg, in.Index)
		if err != nil {
			return nil, err
		}

		var slices []raglit.Slice
		if in.ID != "" {
			sl, ok, err := js.Slice(in.ID)
			if err != nil {
				return nil, huma.Error500InternalServerError("read slice", err)
			}
			if !ok {
				return nil, huma.Error404NotFound("no slice " + in.ID)
			}
			slices = []raglit.Slice{sl}
		} else if slices, err = js.Slices(); err != nil {
			return nil, huma.Error500InternalServerError("read slices", err)
		}

		out := &materializeOut{}
		for _, sl := range slices {
			n, err := raglit.MaterializeSlice(st, sl)
			if err != nil {
				// One unbuildable slice must not abandon the rest — a parent that
				// has not been ingested yet is an ordinary state, not a failure of
				// the whole operation.
				out.Body.Failed = append(out.Body.Failed, fmt.Sprintf("%s: %v", sl.ID, err))
				continue
			}
			out.Body.Built++
			out.Body.Pages += n
		}
		return out, nil
	}
}

// Rereading, daemon-side.
//
// A reread purges a document's cached page OCR and reads it again, and it exists
// because a re-index alone cannot fix a bad read: the page cache returns the
// same answer. Both halves are writes to the index, so both belong to the
// daemon — a CLI doing it locally either fights the worker pool for the file or,
// on a daemon-routed project, quietly purges a DIFFERENT index from the one in
// service and leaves the bad read exactly where it was.

type rereadIn struct {
	Index string `query:"index" doc:"index name (default: the default index)"`
	Path  string `query:"path" required:"true" doc:"document path to purge and re-read"`
}

type rereadOut struct {
	Body struct {
		Purged int   `json:"purged"`
		JobID  int64 `json:"job_id"`
	}
}

func rereadOp(reg *raglit.Registry) func(context.Context, *rereadIn) (*rereadOut, error) {
	return func(ctx context.Context, in *rereadIn) (*rereadOut, error) {
		// A relative local path is not a document the daemon can find. It resolves
		// against the daemon's working directory, which is whatever directory the
		// daemon was started in and has nothing to do with the caller's — so it
		// either names the wrong file or, far more often, no file at all, and the
		// failure surfaces a stage later as `pdftotext: exit status 1`. Worse, the
		// enqueue that follows would insert it as a NEW document, giving one file
		// two rows in the index, the second permanently unreadable. Say so here.
		if u, uerr := url.Parse(in.Path); uerr == nil && u.Scheme == "" && !filepath.IsAbs(in.Path) {
			return nil, huma.Error400BadRequest(fmt.Sprintf(
				"path %q is relative — the daemon cannot resolve it against your working directory; pass an absolute path", in.Path))
		}
		st, err := writeIdx(ctx, reg, in.Index)
		if err != nil {
			return nil, err
		}
		n, err := st.PurgeDocPageCache(ctx, in.Path)
		if err != nil {
			return nil, huma.Error500InternalServerError("purge page cache", err)
		}
		// Fresh, so the unchanged-bytes check and the cross-index pool cannot hand
		// back the very read that was just purged.
		id, err := st.EnqueueFresh(in.Path, "", true)
		if err != nil {
			return nil, huma.Error500InternalServerError("enqueue", err)
		}
		out := &rereadOut{}
		out.Body.Purged, out.Body.JobID = n, id
		return out, nil
	}
}

// Sketch building, daemon-side.
//
// Sketches are rows in the index, so building them is a write and belongs to the
// daemon. Left in the CLI it lands in whichever index that process opened, which
// on a daemon-routed project is the local one — and then `similar` reports over
// the daemon's index and finds nothing sketched, having just been told it
// sketched everything. The read and the write have to reach the same database.

type sketchIn struct {
	Index   string `query:"index" doc:"index name (default: the default index)"`
	Rebuild bool   `query:"rebuild" doc:"clear every sketch first (after a recipe change)"`
	Width   int    `query:"width" doc:"shingle width in folded chars (0 = default)"`
	Mod     int    `query:"mod" doc:"sample divisor (0 = default)"`
}

type sketchOut struct {
	Body struct {
		Sketched int      `json:"sketched"`
		Recipe   string   `json:"recipe"`
		Skipped  []string `json:"skipped,omitempty"`
	}
}

func sketchOp(reg *raglit.Registry) func(context.Context, *sketchIn) (*sketchOut, error) {
	return func(ctx context.Context, in *sketchIn) (*sketchOut, error) {
		st, err := writeIdx(ctx, reg, in.Index)
		if err != nil {
			return nil, err
		}
		w, m := in.Width, in.Mod
		if w <= 0 {
			w = raglit.FoldWidth
		}
		if m <= 0 {
			m = raglit.SampleMod
		}
		if in.Rebuild {
			// A recipe change invalidates every stored row. Clearing beats relying
			// on the per-document replace: a document deleted since the last build
			// would otherwise keep its rows forever and go on generating candidates.
			if err := st.ClearSketches(); err != nil {
				return nil, huma.Error500InternalServerError("clear sketches", err)
			}
		}
		n, errs := st.SketchAll(w, m)
		out := &sketchOut{}
		out.Body.Sketched, out.Body.Recipe = n, raglit.Recipe(w, m)
		for _, e := range errs {
			out.Body.Skipped = append(out.Body.Skipped, e.Error())
		}
		return out, nil
	}
}

// Recording a page correction, daemon-side.
//
// The correction itself is durable the moment it reaches raglit-audit.jsonl, and
// the CLI could append that alone. But a correction also changes the ACTIVE
// reading of a page, and the row history of readings lives in the index — which
// the daemon owns as single writer. A CLI writing those rows would be the second
// writer the daemon exists to prevent.
//
// So both halves happen here: append to the trail, and let the change hook write
// the new reading row and mark the previous one superseded.

type correctIn struct {
	Project string `query:"project" required:"true" doc:"project directory holding the audit trail"`
	Index   string `query:"index" doc:"index name (default: the default index)"`
	Doc     string `query:"doc" required:"true" doc:"document path the correction is for"`
	Page    int    `query:"page" required:"true" doc:"page number, the document's own"`
	Note    string `query:"note" doc:"how the correction was established"`
	By      string `query:"by" doc:"who checked it"`
	RawBody []byte `doc:"the corrected text for that page"`
}

type correctOut struct {
	Body struct {
		Doc      string `json:"doc"`
		Page     int    `json:"page"`
		Chars    int    `json:"chars"`
		Readings int    `json:"readings"`
	}
}

func correctPageOp(reg *raglit.Registry) func(context.Context, *correctIn) (*correctOut, error) {
	return func(ctx context.Context, in *correctIn) (*correctOut, error) {
		if err := requireAdmin(ctx, reg); err != nil {
			return nil, err
		}
		if len(in.RawBody) == 0 {
			return nil, huma.Error400BadRequest("no corrected text in the request body")
		}
		js, err := openProjectJudgements(in.Project)
		if err != nil {
			return nil, huma.Error400BadRequest("open judgements", err)
		}
		defer js.Close()

		st, err := writeIdx(ctx, reg, in.Index)
		if err != nil {
			return nil, err
		}
		// The hook that turns a changed active reading into rows. Registered
		// before the write, so this correction is the first one it sees.
		raglit.RecordReadingsInto(js, st)

		if err := js.PutPageCorrection(raglit.PageCorrection{
			Doc: in.Doc, Page: in.Page, Text: string(in.RawBody),
			Note: in.Note, By: in.By, At: time.Now().UTC().Format("2006-01-02"),
		}); err != nil {
			return nil, huma.Error400BadRequest("record correction", err)
		}

		readings, _ := st.PageReadings(ctx, in.Doc, in.Page)
		out := &correctOut{}
		out.Body.Doc, out.Body.Page = in.Doc, in.Page
		out.Body.Chars, out.Body.Readings = len(in.RawBody), len(readings)
		return out, nil
	}
}

// Withdrawing, daemon-side.
//
// Both halves are writes — an event appended to the project's trail, and rows
// removed from the index — so both belong to the daemon for the reason
// storeroute.go gives: a CLI writing the index behind the daemon's back is the
// second writer the daemon exists to prevent, and on a daemon-routed project it
// would write the WRONG index besides.

type withdrawIn struct {
	Project string `query:"project" doc:"project directory holding the audit trail (default: derived from the path)"`
	Index   string `query:"index" doc:"index name (default: the default index)"`
	Path    string `query:"path" required:"true" doc:"document to rule out of the corpus"`
	Reason  string `query:"reason" required:"true" doc:"grounds — a withdrawal without them is a delete"`
	By      string `query:"by" doc:"who decided"`
}

type withdrawOut struct {
	Body struct {
		Path string `json:"path"`
		// References are fragments in OTHER documents that cite this one. Reported,
		// never rewritten: a reference is a claim its author made, and editing it
		// here would change that document's meaning without them knowing.
		References []raglit.Reference `json:"references,omitempty"`
	}
}

func withdrawOp(reg *raglit.Registry) func(context.Context, *withdrawIn) (*withdrawOut, error) {
	return func(ctx context.Context, in *withdrawIn) (*withdrawOut, error) {
		if err := requireAdmin(ctx, reg); err != nil {
			return nil, err
		}
		if strings.TrimSpace(in.Reason) == "" {
			return nil, huma.Error400BadRequest("a withdrawal needs grounds — without them this is a delete")
		}
		proj, err := resolveProjectDir(in.Project, in.Path)
		if err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		js, err := openProjectJudgements(proj)
		if err != nil {
			return nil, huma.Error400BadRequest("open judgements", err)
		}
		defer js.Close()
		st, err := writeIdx(ctx, reg, in.Index)
		if err != nil {
			return nil, err
		}
		w := raglit.Withdrawal{Path: in.Path, Reason: in.Reason, By: in.By,
			At: time.Now().UTC().Format("2006-01-02")}
		// References BEFORE the removal, or the document's own fragments are
		// already gone and a self-citation cannot be told from a dangling one.
		refs, _ := st.ReferencesTo(ctx, in.Path)
		// Trail first, index second: a process that dies between leaves a ruling
		// recorded and unapplied, which a re-run fixes. The reverse loses the
		// grounds and keeps the deletion.
		if err := js.Withdraw(w); err != nil {
			return nil, huma.Error400BadRequest("record withdrawal", err)
		}
		if err := st.Withdraw(w); err != nil {
			return nil, huma.Error500InternalServerError("apply withdrawal", err)
		}
		out := &withdrawOut{}
		out.Body.Path, out.Body.References = in.Path, refs
		return out, nil
	}
}

type withdrawalsIn struct {
	Project string `query:"project" doc:"project directory; when given, the index is namespaced from its config"`
	Index   string `query:"index" doc:"index name (default: the default index)"`
}

type withdrawalsOut struct {
	Body struct {
		Withdrawals []raglit.Withdrawal `json:"withdrawals"`
	}
}

func withdrawalsOp(reg *raglit.Registry) func(context.Context, *withdrawalsIn) (*withdrawalsOut, error) {
	return func(ctx context.Context, in *withdrawalsIn) (*withdrawalsOut, error) {
		index, err := resolveIndexFromProject(ctx, reg, in.Index, in.Project)
		if err != nil {
			return nil, err
		}
		st, err := readIdx(ctx, reg, index)
		if err != nil {
			return nil, err
		}
		ws, err := st.Withdrawals()
		if err != nil {
			return nil, huma.Error500InternalServerError("list withdrawals", err)
		}
		out := &withdrawalsOut{}
		out.Body.Withdrawals = ws
		return out, nil
	}
}

// The health report: what is wrong with an index, in one request.
//
// Every fact in it was already recorded and none of it was anywhere a person
// looks. Nine documents were missing from a corpus for a week because their jobs
// failed and no view listed failed jobs.

type problemsIn struct {
	Project string `query:"project" doc:"project directory; when given, the index is namespaced from its config"`
	Index   string `query:"index" doc:"index name (default: the default index)"`
	Kind    string `query:"kind" doc:"only this kind (no-fragments, no-pages, job-failed, segment-degraded, llm-retries, withdrawn, unresolved-type)"`
}

type problemsOut struct {
	Body struct {
		Problems []raglit.Problem `json:"problems"`
		// Counts by kind, so a caller can render a summary without walking the
		// list — and so a UI badge does not need the whole report.
		Counts map[string]int `json:"counts"`
	}
}

func problemsOp(reg *raglit.Registry, home raglit.Home) func(context.Context, *problemsIn) (*problemsOut, error) {
	return func(ctx context.Context, in *problemsIn) (*problemsOut, error) {
		index, err := resolveIndexFromProject(ctx, reg, in.Index, in.Project)
		if err != nil {
			return nil, err
		}
		st, err := readIdx(ctx, reg, index)
		if err != nil {
			return nil, err
		}
		ps, err := st.Problems(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError("collect problems", err)
		}
		// Probe configured endpoints: a down one replaces the per-document 503
		// noise that documents calling it would each report separately at embed.
		cfg, _, _ := raglit.LoadConfig(home)
		ep := raglit.ProbeEndpoints(ctx, &cfg)
		suppressEmbed := len(ep) > 0
		out := &problemsOut{}
		out.Body.Counts = map[string]int{}
		out.Body.Problems = make([]raglit.Problem, 0, len(ps)+len(ep))
		for _, p := range ps {
			if suppressEmbed && p.Kind == raglit.ProblemJobFailed && p.Stage == "embed" {
				continue
			}
			out.Body.Counts[string(p.Kind)]++
			if in.Kind != "" && string(p.Kind) != in.Kind {
				continue
			}
			out.Body.Problems = append(out.Body.Problems, p)
		}
		for _, p := range ep {
			out.Body.Counts[string(p.Kind)]++
			if in.Kind != "" && string(p.Kind) != in.Kind {
				continue
			}
			out.Body.Problems = append(out.Body.Problems, p)
		}
		return out, nil
	}
}

// Restoring a withdrawn document, daemon-side.
//
// The withdrawal stays in the trail — a decision reversed is still a decision
// that was made — and a doc.restore is appended after it. Restoring does NOT
// re-index: the file has to be ingested again, which is the caller's next step
// and is now unblocked.

type restoreIn struct {
	Project string `query:"project" doc:"project directory holding the audit trail (default: derived from the path)"`
	Index   string `query:"index" doc:"index name (default: the default index)"`
	Path    string `query:"path" required:"true" doc:"document to return to the corpus"`
	By      string `query:"by" doc:"who decided"`
}

func restoreOp(reg *raglit.Registry) func(context.Context, *restoreIn) (*okOut, error) {
	return func(ctx context.Context, in *restoreIn) (*okOut, error) {
		if err := requireAdmin(ctx, reg); err != nil {
			return nil, err
		}
		proj, err := resolveProjectDir(in.Project, in.Path)
		if err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		js, err := openProjectJudgements(proj)
		if err != nil {
			return nil, huma.Error400BadRequest("open judgements", err)
		}
		defer js.Close()
		st, err := writeIdx(ctx, reg, in.Index)
		if err != nil {
			return nil, err
		}
		if err := js.Restore(in.Path, in.By); err != nil {
			return nil, huma.Error400BadRequest("record restore", err)
		}
		if err := st.Restore(in.Path); err != nil {
			return nil, huma.Error500InternalServerError("apply restore", err)
		}
		out := &okOut{}
		out.Body.OK = true
		return out, nil
	}
}

// resolveProjectDir finds the project a document belongs to.
//
// The caller names it when it knows — kgraph does, because its root IS that
// directory. The UI does not: it has an index name and a document path, and an
// index name is a namespace rather than a location. So the path answers instead:
// a project is the nearest ancestor holding a .raglit/, which is the same rule
// raglit.ProjectDir applies to a working directory.
func resolveProjectDir(explicit, docPath string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	if !filepath.IsAbs(docPath) {
		return "", fmt.Errorf("no project given and %q is not an absolute path to derive one from", docPath)
	}
	for dir := filepath.Dir(docPath); ; {
		if fi, err := os.Stat(filepath.Join(dir, ".raglit")); err == nil && fi.IsDir() {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("no .raglit/ above %q — name the project explicitly", docPath)
		}
		dir = parent
	}
}

// Identity, daemon-side.
//
// A write, so it belongs to the daemon for the reason storeroute.go gives — and
// this one needs the model besides, which the daemon has and a read-only CLI
// does not. Two operations behind one endpoint, told apart by whether a name was
// given: with one, a PERSON is saying what the document is; without, the model
// is asked.

type identifyIn struct {
	Index   string `query:"index" doc:"index name (default: the default index)"`
	Project string `query:"project" doc:"project directory (unused; accepted so the CLI can send one query shape)"`
	Path    string `query:"path" required:"true" doc:"the document to identify"`
	Name    string `query:"name" doc:"a person's caption for this document; empty → ask the model"`
	Summary string `query:"summary" doc:"a person's summary (with name)"`
	Kind    string `query:"kind" doc:"a person's kind (with name)"`
	By      string `query:"by" doc:"who is recording it (with name)"`
	Force   bool   `query:"force" doc:"re-generate a caption that already exists (never a person's)"`
}

type identifyOut struct {
	Body struct {
		Path     string             `json:"path"`
		Identity raglit.DocIdentity `json:"identity"`
		// Kept reports that the document already had an identity this call must
		// not replace — not an error, and the difference matters to a caller
		// sweeping a corpus.
		Kept bool `json:"kept,omitempty"`
	}
}

func identifyOp(reg *raglit.Registry) func(context.Context, *identifyIn) (*identifyOut, error) {
	return func(ctx context.Context, in *identifyIn) (*identifyOut, error) {
		st, err := writeIdx(ctx, reg, in.Index)
		if err != nil {
			return nil, err
		}
		out := &identifyOut{}
		out.Body.Path = in.Path
		if strings.TrimSpace(in.Name) != "" || strings.TrimSpace(in.Summary) != "" || strings.TrimSpace(in.Kind) != "" {
			id, err := st.RecordIdentity(ctx, in.Path,
				raglit.DocIdentity{Name: in.Name, Summary: in.Summary, Kind: in.Kind}, in.By)
			if err != nil {
				return nil, huma.Error400BadRequest("record identity", err)
			}
			out.Body.Identity = id
			return out, nil
		}
		id, err := st.IdentifyDocument(ctx, in.Path, in.Force)
		switch {
		case errors.Is(err, raglit.ErrIdentityKept):
			out.Body.Identity, out.Body.Kept = id, true
			return out, nil
		case errors.Is(err, raglit.ErrNoIdentifier):
			return nil, huma.Error400BadRequest("this daemon has no identity model configured")
		case err != nil:
			return nil, huma.Error500InternalServerError("identify", err)
		}
		out.Body.Identity = id
		return out, nil
	}
}

// Queueing captions, daemon-side.
//
// Enqueue returns immediately with a count; the daemon's identity worker drains
// the rows at the endpoint's real concurrency (raglit.Runner). That split
// is the point: a 400-document sweep is durable the moment this returns, so the
// client can be closed, and nothing depends on a CLI staying alive for an hour.

type enqueueIdentityIn struct {
	Index string `query:"index" doc:"index name (default: the default index)"`
	Path  string `query:"path" doc:"one document; empty → every document with no caption yet"`
	Force bool   `query:"force" doc:"re-caption documents that already have one (never a person's)"`
	Mode  string `query:"mode" doc:"which ask: identity (default) | tags (leave the caption alone) | fields (fill out the document type's schema)"`
}

type enqueueIdentityOut struct {
	Body struct {
		Queued int                        `json:"queued"`
		Queue  raglit.IdentityQueueStatus `json:"queue"`
	}
}

func enqueueIdentityOp(reg *raglit.Registry) func(context.Context, *enqueueIdentityIn) (*enqueueIdentityOut, error) {
	return func(ctx context.Context, in *enqueueIdentityIn) (*enqueueIdentityOut, error) {
		st, err := writeIdx(ctx, reg, in.Index)
		if err != nil {
			return nil, err
		}
		// Queued work nothing can do reads as progress. Refused instead, so the
		// caller hears it now rather than finding every job failed later.
		if !reg.HasIdentifier() {
			return nil, huma.Error422UnprocessableEntity("no identity model configured on the daemon — set identity_model in its config (raglit init)")
		}
		one := strings.TrimSpace(in.Path) != ""
		var n int
		var queued bool
		switch in.Mode {
		case raglit.IdentityAskTags:
			if one {
				queued, err = st.EnqueueTags(in.Path, in.Force)
			} else {
				n, err = st.EnqueueMissingTags(in.Force)
			}
		case raglit.IdentityAskFields:
			if one {
				queued, err = st.EnqueueFields(in.Path, in.Force)
			} else {
				n, err = st.EnqueueMissingFields(in.Force)
			}
		default:
			if one {
				queued, err = st.EnqueueIdentity(in.Path, in.Force)
			} else {
				n, err = st.EnqueueMissingIdentities(in.Force)
			}
		}
		if queued {
			n = 1
		}
		if err != nil {
			return nil, huma.Error400BadRequest("enqueue identity", err)
		}
		q, err := st.IdentityQueue()
		if err != nil {
			return nil, huma.Error500InternalServerError("identity queue", err)
		}
		out := &enqueueIdentityOut{}
		out.Body.Queued, out.Body.Queue = n, q
		return out, nil
	}
}

type identityJobsIn struct {
	Index string `query:"index" doc:"index name (default: the default index)"`
	State string `query:"state" doc:"pending|running|done|error; empty = all"`
	Limit int    `query:"limit" doc:"max rows (default 50)"`
}

type identityJobsOut struct {
	Body struct {
		Queue raglit.IdentityQueueStatus `json:"queue"`
		Jobs  []raglit.IdentityJob       `json:"jobs"`
	}
}

func identityJobsOp(reg *raglit.Registry) func(context.Context, *identityJobsIn) (*identityJobsOut, error) {
	return func(ctx context.Context, in *identityJobsIn) (*identityJobsOut, error) {
		st, err := readIdx(ctx, reg, in.Index)
		if err != nil {
			return nil, err
		}
		limit := in.Limit
		if limit <= 0 {
			limit = 50
		}
		q, err := st.IdentityQueue()
		if err != nil {
			return nil, huma.Error500InternalServerError("identity queue", err)
		}
		jobs, err := st.IdentityJobs(in.State, limit)
		if err != nil {
			return nil, huma.Error500InternalServerError("identity jobs", err)
		}
		out := &identityJobsOut{}
		out.Body.Queue, out.Body.Jobs = q, jobs
		if out.Body.Jobs == nil {
			out.Body.Jobs = []raglit.IdentityJob{}
		}
		return out, nil
	}
}

// Forgetting, daemon-side: drop a document row from the index. No trail, no
// grounds, nothing stopping a re-index — see runForget for why this is not a
// withdrawal.

type forgetIn struct {
	Index   string `query:"index" doc:"index name (default: the default index)"`
	Project string `query:"project" doc:"project directory (unused; accepted so the CLI can send one query shape)"`
	Path    string `query:"path" required:"true" doc:"the document to drop from the index"`
}

func forgetOp(reg *raglit.Registry) func(context.Context, *forgetIn) (*okOut, error) {
	return func(ctx context.Context, in *forgetIn) (*okOut, error) {
		st, err := writeIdx(ctx, reg, in.Index)
		if err != nil {
			return nil, err
		}
		if err := st.RemoveDocument(in.Path, true); err != nil {
			return nil, huma.Error500InternalServerError("forget", err)
		}
		out := &okOut{}
		out.Body.OK = true
		return out, nil
	}
}
