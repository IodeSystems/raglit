package main

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/iodesystems/raglit"
)

// A question hit's Refs must survive the daemon/API wire: searchHitRow
// (httpd /search) and taggedHits (serve) both render a Hit, and dropping
// Refs in either loses every citation beyond the one Caveat counts. The
// store-level test proves Hit.Refs; this proves both renderers carry it,
// including quotes and refs beyond the first, and that own-words hits
// carry none.
func TestQuestionHitRefsSurviveBothRenderers(t *testing.T) {
	want := []raglit.QuestionRef{
		{Page: 1, Ord: 0, Quote: "conveys the parcel to the buyer"},
		{Page: 2, Ord: 1},
	}
	hits := []indexedHit{
		{index: "default", hit: raglit.Hit{
			Path: "file:///corpus/q.pdf", Title: "q.pdf", Page: 0,
			Text: "What parcel does the deed convey?", Origin: "question", Refs: want,
		}},
		{index: "default", hit: raglit.Hit{
			Path: "file:///corpus/q.pdf", Title: "q.pdf", Page: 1,
			Text: "The deed conveys the parcel to the buyer.",
		}},
	}

	decode := func(t *testing.T, raw []byte) []struct {
		Origin string               `json:"origin"`
		Caveat string               `json:"caveat"`
		Refs   []raglit.QuestionRef `json:"refs"`
	} {
		t.Helper()
		var out struct {
			Hits []struct {
				Origin string               `json:"origin"`
				Caveat string               `json:"caveat"`
				Refs   []raglit.QuestionRef `json:"refs"`
			} `json:"hits"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		if len(out.Hits) != 2 {
			t.Fatalf("got %d hits, want 2", len(out.Hits))
		}
		return out.Hits
	}
	check := func(t *testing.T, name string, rows []struct {
		Origin string               `json:"origin"`
		Caveat string               `json:"caveat"`
		Refs   []raglit.QuestionRef `json:"refs"`
	}) {
		t.Helper()
		if rows[0].Origin != "question" || !reflect.DeepEqual(rows[0].Refs, want) {
			t.Errorf("%s: question hit refs = %+v (origin %q), want %+v", name, rows[0].Refs, rows[0].Origin, want)
		}
		if !strings.Contains(strings.ToLower(rows[0].Caveat), "question") {
			t.Errorf("%s: caveat %q does not say question", name, rows[0].Caveat)
		}
		if rows[1].Refs != nil {
			t.Errorf("%s: own-words hit carries refs %+v, want nil", name, rows[1].Refs)
		}
	}

	// httpd /search row.
	rows := make([]hitRow, len(hits))
	for i, ih := range hits {
		rows[i] = searchHitRow(ih)
	}
	raw, err := json.Marshal(map[string]any{"hits": rows})
	if err != nil {
		t.Fatal(err)
	}
	check(t, "searchHitRow", decode(t, raw))

	// serve (MCP) renderer.
	raw, err = json.Marshal(taggedHits(hits))
	if err != nil {
		t.Fatal(err)
	}
	check(t, "taggedHits", decode(t, raw))
}
