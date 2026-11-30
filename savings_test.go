package raglit

import (
	"context"
	"strings"
	"testing"
)

// Two people import the same document into their own layers over an empty base:
// one copy is the cost a maintained base would have spared.
func TestProjectSavings_CountsCopiesBeyondTheFirst(t *testing.T) {
	reg := aclRegistry(t)
	ctx := context.Background()
	a, err := reg.RegisterProject(as("alice"), "proj", "")
	if err != nil {
		t.Fatal(err)
	}
	b, err := reg.RegisterProject(as("bob"), "proj", "")
	if err != nil {
		t.Fatal(err)
	}
	put := func(who, index, path, hash, text string) {
		t.Helper()
		st, err := reg.Write(as(who), index)
		if err != nil {
			t.Fatal(err)
		}
		must(t, st.Ingest(ctx, Document{Path: path, Title: path, Fragments: []Fragment{{Text: text}, {Text: text + " again"}}}))
		must(t, st.SetDocumentHash(path, hash))
	}
	put("alice", a.Public, "file:///a/spec.md", "h-spec", "the shared spec")
	put("bob", b.Public, "file:///b/spec.md", "h-spec", "the shared spec")
	put("bob", b.Public, "file:///b/own.md", "h-own", "only bob has this")

	rep, err := reg.ProjectSavings(as("carol"), "proj")
	if err != nil {
		t.Fatal(err)
	}
	if rep.DuplicateDocuments != 1 || rep.DuplicatePassages != 2 {
		t.Fatalf("copies: %+v", rep)
	}
	if !rep.Recommend || rep.FanoutWithBase != 2 || rep.FanoutNow < 3 {
		t.Fatalf("recommendation: %+v", rep)
	}
	// Carol reads only the public layers; the private ones do not count.
	for _, l := range rep.Layers {
		if l.Name == a.Private || l.Name == b.Private {
			t.Fatalf("a private layer was counted for carol: %+v", rep.Layers)
		}
	}

	// A base that holds documents of its own is already maintained.
	put("alice", a.Base, "file:///base/spec.md", "h-spec", "the shared spec")
	if rep, _ = reg.ProjectSavings(as("carol"), "proj"); rep.Recommend {
		t.Fatalf("a base with documents should not be recommended again: %+v", rep)
	}
}

// savingsSharedDocs imports two documents (A: recorded, B: unrecorded) into
// two layers over an empty base, so the report has two duplicate copies to
// account for.
func savingsSharedDocs(t *testing.T) (*Registry, string, string) {
	t.Helper()
	reg := aclRegistry(t)
	ctx := context.Background()
	a, err := reg.RegisterProject(as("alice"), "proj", "")
	if err != nil {
		t.Fatal(err)
	}
	b, err := reg.RegisterProject(as("bob"), "proj", "")
	if err != nil {
		t.Fatal(err)
	}
	docs := []struct{ who, index, path, hash, text string }{
		{"alice", a.Public, "file:///a/spec.md", "h-a", "shared A"},
		{"alice", a.Public, "file:///a/notes.md", "h-b", "shared B"},
		{"bob", b.Public, "file:///b/spec.md", "h-a", "shared A"},
		{"bob", b.Public, "file:///b/notes.md", "h-b", "shared B"},
	}
	for _, d := range docs {
		st, err := reg.Write(as(d.who), d.index)
		if err != nil {
			t.Fatal(err)
		}
		must(t, st.Ingest(ctx, Document{Path: d.path, Title: d.path, Fragments: []Fragment{{Text: d.text}}}))
		must(t, st.SetDocumentHash(d.path, d.hash))
	}
	return reg, a.Public, b.Public
}

func TestSavingsRowMarkedEstimatedWhenNoTokenData(t *testing.T) {
	reg, _, _ := savingsSharedDocs(t)
	// No ingest_jobs row at all: the copies' LLM spend was never recorded, so
	// the report must keep the proxies and say the estimate is one.
	rep, err := reg.ProjectSavings(as("carol"), "proj")
	if err != nil {
		t.Fatal(err)
	}
	if rep.DuplicateDocuments != 2 {
		t.Fatalf("copies: %+v", rep)
	}
	if rep.DuplicateTokenInput != 0 || rep.DuplicateTokenOutput != 0 {
		t.Fatalf("no token data, yet the report shows tokens: %+v", rep)
	}
	if !rep.TokensEstimated {
		t.Fatalf("rows with no recorded tokens are not marked estimated: %+v", rep)
	}
	if !strings.Contains(strings.ToLower(rep.Note), "estimated") {
		t.Fatalf("the note does not mark the estimate as one: %q", rep.Note)
	}
	// The proxies are the estimate: they are still counted, unchanged by the
	// token work.
	if rep.DuplicatePassages == 0 {
		t.Fatalf("the proxy estimate is gone: %+v", rep)
	}
}

func TestSavingsTotalsRecordedReplaceProxyWithoutDoubleCounting(t *testing.T) {
	reg, _, bobPub := savingsSharedDocs(t)
	// Bob's copy of doc A gets a finished job whose LLM calls reported usage;
	// every other copy has no job row. The recorded copy is the one a
	// maintained base spares (it has model time; the others have none), so it
	// is deterministically the one whose tokens land in the totals. The
	// unrecorded copy of doc B keeps its proxies and contributes no tokens —
	// so no copy is counted twice.
	st, err := reg.Write(as("bob"), bobPub)
	if err != nil {
		t.Fatal(err)
	}
	// The raw insert is the same row the worker's completeJob would write
	// (queue.go): a done job in a mode that did model work.
	if _, err := st.db.Exec(
		`INSERT INTO ingest_jobs (url, state, mode, enqueued_at, token_input, token_output, token_estimated)
		 VALUES (?, 'done', 'text-overlap', 0, 1200, 300, 1)`,
		"/b/spec.md"); err != nil {
		t.Fatal(err)
	}

	rep, err := reg.ProjectSavings(as("carol"), "proj")
	if err != nil {
		t.Fatal(err)
	}
	if rep.DuplicateDocuments != 2 {
		t.Fatalf("copies: %+v", rep)
	}
	// Recorded counts, exactly once: the recorded copy's 1200/300, and nothing
	// from the unrecorded copy.
	if rep.DuplicateTokenInput != 1200 || rep.DuplicateTokenOutput != 300 {
		t.Fatalf("token totals = %d/%d, want 1200/300 (the recorded copy, counted once): %+v",
			rep.DuplicateTokenInput, rep.DuplicateTokenOutput, rep)
	}
	// The recorded count was partly estimated (embed reports ceil(bytes/4)),
	// and the unrecorded copy is an estimate too.
	if !rep.TokensEstimated {
		t.Fatalf("a copy with an estimated part is not marked: %+v", rep)
	}
	// The recorded copy's proxies are not also counted: the note says 1 of 2
	// copies is recorded, so 1 falls back to the estimate.
	if !strings.Contains(rep.Note, "1 of the 2 copies") {
		t.Fatalf("the note does not split recorded from estimated copies: %q", rep.Note)
	}
}


