package raglit

import (
	"context"
	"path/filepath"
	"os"
	"testing"
)

// TestProcessJobRecordsTokenUsageOnIngestJob: a job whose LLM calls report
// usage lands with token_input/token_output on its ingest_jobs row; a job with
// no usage has 0/0 and the estimated flag clear.
func TestProcessJobRecordsTokenUsageOnIngestJob(t *testing.T) {
	// --- Case 1: usage reported (embed role, via the usageServer) ---
	base := usageServer(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "tok.md")
	if err := os.WriteFile(src, []byte("Alpha bravo charlie delta echo foxtrot golf hotel."), 0o644); err != nil {
		t.Fatal(err)
	}
	s := testStore(t)
	m := Models{
		Embed:   ModelRole{BaseURL: base, Model: "emb"},
		OCR:     noTesseract,
		Channels: NewChannels(),
	}
	s.SetEmbedder(m.Embedder())
	w := NewWorker(s, m, nil)

	id, err := s.Enqueue("file://"+src, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.ProcessOne(context.Background()); err != nil {
		t.Fatal(err)
	}

	var in, out, est int
	row := s.db.QueryRow(
		`SELECT token_input, token_output, token_estimated FROM ingest_jobs WHERE id=?`, id)
	if err := row.Scan(&in, &out, &est); err != nil {
		t.Fatal(err)
	}
	// The embed server reports prompt_tokens=3 (ceil(10/4)), completion=0.
	// We expect at least the embed contribution.
	if in <= 0 {
		t.Errorf("token_input=%d, want > 0 (embed reported)", in)
	}
	if est != 1 {
		t.Errorf("token_estimated=%d, want 1 (embed is an estimate)", est)
	}

	// --- Case 2: no usage (offline worker, no embedder) ---
	dir2 := t.TempDir()
	src2 := filepath.Join(dir2, "plain.md")
	if err := os.WriteFile(src2, []byte("hello world\n\nsecond line"), 0o644); err != nil {
		t.Fatal(err)
	}
	s2 := testStore(t)
	w2 := &Worker{Store: s2} // no segmenter, no embedder → no LLM calls

	id2, err := s2.Enqueue("file://"+src2, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w2.ProcessOne(context.Background()); err != nil {
		t.Fatal(err)
	}

	row2 := s2.db.QueryRow(
		`SELECT token_input, token_output, token_estimated FROM ingest_jobs WHERE id=?`, id2)
	if err := row2.Scan(&in, &out, &est); err != nil {
		t.Fatal(err)
	}
	if in != 0 || out != 0 || est != 0 {
		t.Errorf("no-usage job: token_input=%d token_output=%d token_estimated=%d, want 0/0/0", in, out, est)
	}
}
