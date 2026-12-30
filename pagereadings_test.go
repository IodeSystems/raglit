package raglit

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// A correction is an attestation that a better reading exists — not an erasure.
// The old text stays as a row, marked inactive, because it is what the index
// held when the document was cited and what a stale quotation still matches.
func TestReadingsAccumulateAndTheOldOneIsKept(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(filepath.Join(dir, "index.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	js, err := OpenJudgements(AuditPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	defer js.Close()
	RecordReadingsInto(js, s)

	doc := "/corpus/survey.pdf"
	// A machine read, then a person's correction of it.
	if err := js.PutPageCorrection(PageCorrection{
		Doc: doc, Page: 1, Text: "AF 201503110045 MARA G. DACE",
		Supersedes: "AF 2015031104 DACF",
		Note:       "read at 200%", By: "carl", At: "2026-07-31",
	}); err != nil {
		t.Fatal(err)
	}

	got, err := s.PageReadings(context.Background(), doc, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("want two rows — the machine read and the correction — got %d: %+v", len(got), got)
	}
	if got[0].Source != "machine" || got[0].Active {
		t.Errorf("the machine read must be kept and inactive: %+v", got[0])
	}
	if got[0].Text != "AF 2015031104 DACF" {
		t.Errorf("the superseded text was not preserved: %q", got[0].Text)
	}
	if got[1].Source != "corrected" || !got[1].Active {
		t.Errorf("the correction must be the active reading: %+v", got[1])
	}
	if got[1].Seq <= got[0].Seq {
		t.Errorf("readings must be ordered: %d then %d", got[0].Seq, got[1].Seq)
	}
	if got[1].By != "carl" || got[1].Note != "read at 200%" {
		t.Errorf("who checked it and how must survive: %+v", got[1])
	}

	// A second correction supersedes the first; all three stay.
	if err := js.PutPageCorrection(PageCorrection{
		Doc: doc, Page: 1, Text: "AF 201503110045 MARA G. DACE, cert 20123169", By: "carl",
	}); err != nil {
		t.Fatal(err)
	}
	got, _ = s.PageReadings(context.Background(), doc, 1)
	if len(got) != 3 {
		t.Fatalf("want three rows after a second correction, got %d", len(got))
	}
	active := 0
	for _, r := range got {
		if r.Active {
			active++
		}
	}
	if active != 1 {
		t.Errorf("exactly one reading may be active, got %d", active)
	}
	if !got[2].Active {
		t.Errorf("the newest reading must be the active one: %+v", got[2])
	}
}

// An ingest run that OCRs a page under a per-index strategy leaves a
// page_readings row naming that strategy — config and record agree. An OCR
// with no strategy named records an empty one, as before.
func TestPageReadingsRecordsStrategyUsed(t *testing.T) {
	s := openMem(t)
	ctx := context.Background()

	sg := NewSegmenter(&scriptChatter{replies: []string{
		`{"continues_previous":false,"fragments":[{"text":"survey page text"}]}`,
	}})
	ocr := NewOCR(&okChatter{text: "survey page text"})
	ocr.Strategy = "survey"
	if _, _, err := s.ingestUnits(ctx, sg, ocr, "survey.pdf", "Survey",
		[]ingestUnit{{page: 1, mime: "image/png", data: []byte("img")}}, FragConfig{}, nil); err != nil {
		t.Fatal(err)
	}
	got, err := s.PageReadings(ctx, "survey.pdf", 1)
	if err != nil || len(got) != 1 {
		t.Fatalf("readings = %d, %v", len(got), err)
	}
	if got[0].Strategy != "survey" {
		t.Errorf("reading strategy = %q, want the strategy actually used %q: %+v", got[0].Strategy, "survey", got[0])
	}
	// The other read paths carry the column too, not just PageReadings.
	if act, err := s.ActiveReadings(ctx, "survey.pdf"); err != nil || act[1].Strategy != "survey" {
		t.Errorf("ActiveReadings strategy = %q, %v", act[1].Strategy, err)
	}
	hist, herr := s.DocReadingHistory("survey.pdf")
	if herr != nil || len(hist) != 1 || hist[0].Strategy != "survey" {
		t.Errorf("DocReadingHistory = %+v, %v, want one row naming survey", hist, herr)
	}

	// No strategy named (pure project default): the row records ''.
	sg2 := NewSegmenter(&scriptChatter{replies: []string{
		`{"continues_previous":false,"fragments":[{"text":"plain page text"}]}`,
	}})
	plain := NewOCR(&okChatter{text: "plain page text"})
	if _, _, err := s.ingestUnits(ctx, sg2, plain, "plain.pdf", "Plain",
		[]ingestUnit{{page: 1, mime: "image/png", data: []byte("img2")}}, FragConfig{}, nil); err != nil {
		t.Fatal(err)
	}
	got, err = s.PageReadings(ctx, "plain.pdf", 1)
	if err != nil || len(got) != 1 {
		t.Fatalf("plain readings = %d, %v", len(got), err)
	}
	if got[0].Strategy != "" {
		t.Errorf("unnamed-strategy reading = %q, want empty", got[0].Strategy)
	}
}

// Re-reading a document nobody corrected must not grow a row per read.
func TestAnIdenticalRereadIsNotANewVersion(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(filepath.Join(dir, "index.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if err := s.AddPageReading(ctx, PageReading{
			Doc: "/x.pdf", Page: 1, Text: "same text every time", Source: "machine",
		}); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := s.PageReadings(ctx, "/x.pdf", 1)
	if len(got) != 1 {
		t.Errorf("identical re-reads made %d rows, want 1", len(got))
	}
}

// Every reading says WHO produced it, and a machine never unseats a person.
//
// Re-reading is routine — a new model, a --fresh ingest — and each re-read
// arrives claiming to be the latest word on the page. If the newest always won,
// the first re-OCR after a correction would quietly put the machine's text back
// in force and the correction would survive only as history.
func TestPageReadings_SourcedAndAPersonHoldsTheSeat(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	const doc = "/corpus/ros.pdf"

	if err := s.AddPageReading(ctx, PageReading{Doc: doc, Page: 1,
		Text: "CERTIFICATE NO. 2015031104", Source: "machine",
		Engine: "vision", Model: "Qwen3-6-27B-MPT"}); err != nil {
		t.Fatal(err)
	}
	if err := s.AddPageReading(ctx, PageReading{Doc: doc, Page: 1,
		Text: "CERTIFICATE NO. 201503110045", Source: "corrected",
		Note: "read at 150%", By: "carl"}); err != nil {
		t.Fatal(err)
	}
	// A later machine read — a different model, a re-ingest — is RECORDED and
	// does not take the seat.
	if err := s.AddPageReading(ctx, PageReading{Doc: doc, Page: 1,
		Text: "CERTIFICATE NO. 20150311", Source: "machine",
		Engine: "tesseract", Model: "tesseract"}); err != nil {
		t.Fatal(err)
	}

	rs, err := s.PageReadings(ctx, doc, 1)
	if err != nil || len(rs) != 3 {
		t.Fatalf("readings = %d, %v", len(rs), err)
	}
	if rs[0].Engine != "vision" || rs[0].Model != "Qwen3-6-27B-MPT" {
		t.Errorf("the machine reading lost its author: %+v", rs[0])
	}
	if rs[2].Engine != "tesseract" || rs[2].Active {
		t.Errorf("a machine reading unseated a person: %+v", rs[2])
	}
	active, err := s.ActiveReadings(ctx, doc)
	if err != nil {
		t.Fatal(err)
	}
	if a := active[1]; a.Source != "corrected" || a.By != "carl" {
		t.Fatalf("the reading in force is %+v, want the person's", a)
	}
	// And the caption is written from the reading in force, not the newest.
	if err := s.Ingest(ctx, Document{Path: doc, Title: "ros.pdf",
		Fragments: []Fragment{{Page: 1, Ord: 0, Text: "CERTIFICATE NO. 2015031104"}}}); err != nil {
		t.Fatal(err)
	}
	txt, err := s.IdentityText(ctx, doc)
	if err != nil || !strings.Contains(txt, "201503110045") {
		t.Fatalf("identity text = %q, want the corrected reading", txt)
	}
}
