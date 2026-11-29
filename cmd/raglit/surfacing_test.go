package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/iodesystems/raglit"
)

// surfHit is the row the daemon returns in a search response; the measurement
// reads Index (source layer), DocID (winner/runner-up identity) and Score
// (the per-index bm25 score — the fused rank in hybrid mode, not comparable to
// a fixed threshold).
type surfHit struct {
	Index string  `json:"index"`
	DocID string  `json:"doc_id"`
	Score float64 `json:"score"`
}

type surfOut struct {
	Hits     []surfHit `json:"hits"`
	Searched []string  `json:"searched"`
}

// TestMultiUserSurfacing is the raglit-side half of the surfacing validation:
// two users (alice, bob) register the same project, each uploads notes to their
// own public layer, and a search with siblings on (the default) fans out to the
// sibling's public layer. Per query the test records the winner (hits[0]
// DocID + Index), the runner-up (hits[1]), the margin (score delta) and the
// source layer.
//
// It runs two queries per user and they measure two different things:
//
//  1. The on-topic assertion — a query on the user's DISTINCTIVE term alone
//     (one that appears in no sibling note). The user's own note must be
//     hits[0]: a sibling note cannot suppress it, because by construction no
//     sibling note matches the distinctive term. This is the "relevant case"
//     settled by construction, not by a relevance classifier.
//
//  2. The sibling-tie measurement — a query on the shared FILLER term, which
//     appears in every note. RRF fuses by rank-in-index (1/(60+rank)), not by
//     score magnitude: the user's own note is rank 0 in its index, and a
//     sibling's filler note is ALSO rank 0 in the sibling's index, so they tie
//     and map-iteration order decides the winner. The test records the winner
//     identity, source layer, margin and searched set here — it does NOT assert
//     the own note wins, because that is exactly the suppression the issue set
//     out to probe. The margin on the filler query is the measured price of the
//     tie.
func TestMultiUserSurfacing(t *testing.T) {
	srv, fi, reg := authTestServerReg(t)
	alice, bob := fi.token(t, "alice", "raglit", fi.key), fi.token(t, "bob", "raglit", fi.key)

	register := func(tok string) raglit.Registration {
		t.Helper()
		code, body := doAs(t, "POST", srv.URL+"/api/projects/register", tok, `{"project_id":"surf","label":"github.com/x/surf"}`)
		if code != 200 {
			t.Fatalf("register: %d\n%s", code, clip(body, 400))
		}
		var r raglit.Registration
		must(t, json.Unmarshal([]byte(body), &r))
		return r
	}
	ra, rb := register(alice), register(bob)
	if ra.Base != rb.Base || ra.Public == rb.Public {
		t.Fatalf("registrations %+v / %+v", ra, rb)
	}

	upload := func(tok, index, name, text string) {
		t.Helper()
		body := `{"name":"` + name + `","text":"` + text + `"}`
		code, b := doAs(t, "POST", srv.URL+"/api/upload?index="+index, tok, body)
		if code != 200 {
			t.Fatalf("upload %s to %s: %d\n%s", name, index, code, clip(b, 400))
		}
	}
	// Each user's own note carries that user's distinctive term plus the shared
	// filler "quartz"; each user's other note carries only the filler. The
	// distinctive term appears in exactly one note — the user's own — so a
	// query on it has an unambiguous relevant document.
	upload(alice, ra.Public, "a-own.md", "zephyra quartz beacon notes")
	upload(alice, ra.Public, "a-other.md", "quartz beacon filler notes")
	upload(bob, rb.Public, "b-own.md", "glorpib quartz beacon notes")
	upload(bob, rb.Public, "b-other.md", "quartz beacon filler notes")
	drainAll(t, reg)

	// Confirm the two public layers are siblings of one another: the fan-out the
	// measurement exists to probe. Siblings are the branches sharing a parent
	// that the caller may read.
	checkCtx := raglit.WithPrincipal(context.Background(), fi.principal("alice"))
	for name, want := range map[string][]string{ra.Public: {rb.Public}, rb.Public: {ra.Public}} {
		sib := reg.Siblings(checkCtx, name)
		found := false
		for _, s := range sib {
			if s == want[0] {
				found = true
			}
		}
		if !found {
			t.Fatalf("sibling fan-out not set up: %s siblings = %v, want %s among them", name, sib, want[0])
		}
	}

	search := func(tok, query string) surfOut {
		t.Helper()
		_, body := doAs(t, "GET", srv.URL+"/search?q="+url.QueryEscape(query)+"&n=20&mode=bm25", tok, "")
		var out surfOut
		must(t, json.Unmarshal([]byte(body), &out))
		return out
	}

	type user struct {
		name     string
		tok      string
		ownNote  string
		distinct string
	}
	for _, u := range []user{
		{"alice", alice, "a-own.md", "zephyra"},
		{"bob", bob, "b-own.md", "glorpib"},
	} {
		// 1. On-topic assertion: the distinctive term appears only in u's own
		// note, so the own note must be hits[0].
		out := search(u.tok, u.distinct)
		if len(out.Hits) < 1 {
			t.Fatalf("%s: no hits for %q; searched %v", u.name, u.distinct, out.Searched)
		}
		win := out.Hits[0]
		if !strings.Contains(win.DocID, u.ownNote) {
			margin := 0.0
			if len(out.Hits) > 1 {
				margin = out.Hits[0].Score - out.Hits[1].Score
			}
			t.Fatalf("%s: own note %s is not the winner; winner %s (index %s, score %.4f), margin to runner-up %.4f\n  hits: %s",
				u.name, u.ownNote, win.DocID, win.Index, win.Score, margin, dumpHits(out.Hits))
		}
		run := ""
		margin := 0.0
		if len(out.Hits) > 1 {
			run = out.Hits[1].DocID + " (index " + out.Hits[1].Index + ")"
			margin = out.Hits[0].Score - out.Hits[1].Score
		}
		t.Logf("%s on-topic: query=%q winner=%s (layer %s) runner-up=%s margin=%.4f searched=%v",
			u.name, u.distinct, win.DocID, win.Index, run, margin, out.Searched)

		// 2. Sibling-tie measurement: the filler term appears in every note, so
		// the own note and a sibling's filler note tie at rank 0 in their
		// indexes. Record the winner, source layer, margin and searched set —
		// this is where a sibling can suppress the own note, and the test
		// records it rather than asserting against it.
		f := search(u.tok, "quartz")
		if len(f.Hits) < 2 {
			t.Fatalf("%s: filler query %q gave %d hits, want >=2 to measure a margin; searched %v",
				u.name, "quartz", len(f.Hits), f.Searched)
		}
		fOwn := 0
		for i, h := range f.Hits {
			if strings.Contains(h.DocID, u.ownNote) {
				fOwn = i
				break
			}
		}
		suppressed := fOwn != 0
		t.Logf("%s filler (sibling tie): query=%q winner=%s (layer %s) own-note rank=%d suppressed_by_sibling=%v margin=%.4f searched=%v",
			u.name, "quartz", f.Hits[0].DocID, f.Hits[0].Index, fOwn, suppressed,
			f.Hits[0].Score-f.Hits[1].Score, f.Searched)
	}
}

func dumpHits(h []surfHit) string {
	var b strings.Builder
	for i, r := range h {
		if i > 0 {
			b.WriteString("; ")
		}
		fmt.Fprintf(&b, "[%d] %s (index %s, score %.4f)", i, r.DocID, r.Index, r.Score)
	}
	return b.String()
}
