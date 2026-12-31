package raglit

import (
	"context"
	"fmt"
	"testing"
)

func TestActivity_MergedFeedCombinesBothTables(t *testing.T) {
	s := testStore(t)

	// Enqueue one ingest job and one identity job.
	if _, err := s.Enqueue("file:///a.pdf", "A"); err != nil {
		t.Fatal(err)
	}
	// Ingest a document so we can enqueue an identity job.
	if err := s.Ingest(context.Background(), Document{
		Path:      "/corpus/doc.pdf",
		Title:     "doc.pdf",
		Fragments: []Fragment{{Page: 1, Ord: 0, Text: "hello world"}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnqueueIdentity("/corpus/doc.pdf", false); err != nil {
		t.Fatal(err)
	}

	items, err := s.Activity("", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 {
		t.Fatalf("Activity returned %d items; want 2 (one ingest + one identity)", len(items))
	}

	// Check both kinds are present.
	kinds := map[ActivityKind]bool{}
	for _, it := range items {
		kinds[it.Kind] = true
	}
	if !kinds[ActivityIngest] {
		t.Error("no ingest item in merged feed")
	}
	if !kinds[ActivityCaption] {
		t.Error("no caption (identity) item in merged feed")
	}
}

func TestActivity_OrderedByEnqueuedAtDescending(t *testing.T) {
	s := testStore(t)

	// Enqueue three ingest jobs.
	for i, url := range []string{"file:///1.pdf", "file:///2.pdf", "file:///3.pdf"} {
		if _, err := s.Enqueue(url, fmt.Sprintf("doc %d", i)); err != nil {
			t.Fatal(err)
		}
	}

	items, err := s.Activity("", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 {
		t.Fatalf("got %d items; want 3", len(items))
	}
	// enqueued_at DESC: last enqueued should be first.
	if items[0].EnqueuedAt < items[1].EnqueuedAt || items[1].EnqueuedAt < items[2].EnqueuedAt {
		t.Errorf("items not in enqueued_at DESC order: %d, %d, %d",
			items[0].EnqueuedAt, items[1].EnqueuedAt, items[2].EnqueuedAt)
	}
}

func TestActivity_KindFilterNarrowsFeed(t *testing.T) {
	s := testStore(t)

	// One ingest job.
	if _, err := s.Enqueue("file:///a.pdf", "A"); err != nil {
		t.Fatal(err)
	}
	// One identity job (caption mode).
	if err := s.Ingest(context.Background(), Document{
		Path:      "/corpus/doc.pdf",
		Title:     "doc.pdf",
		Fragments: []Fragment{{Page: 1, Ord: 0, Text: "hello"}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnqueueIdentity("/corpus/doc.pdf", false); err != nil {
		t.Fatal(err)
	}

	// Filter to ingest only.
	ingestItems, err := s.Activity("ingest", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(ingestItems) != 1 {
		t.Fatalf("ingest filter: got %d items; want 1", len(ingestItems))
	}
	if ingestItems[0].Kind != ActivityIngest {
		t.Errorf("ingest filter returned kind %q; want ingest", ingestItems[0].Kind)
	}

	// Filter to caption only.
	captionItems, err := s.Activity("caption", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(captionItems) != 1 {
		t.Fatalf("caption filter: got %d items; want 1", len(captionItems))
	}
	if captionItems[0].Kind != ActivityCaption {
		t.Errorf("caption filter returned kind %q; want caption", captionItems[0].Kind)
	}

	// Filter to tags: should be empty.
	tagsItems, err := s.Activity("tags", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(tagsItems) != 0 {
		t.Fatalf("tags filter: got %d items; want 0", len(tagsItems))
	}

	// Filter to extract: should be empty.
	extractItems, err := s.Activity("extract", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(extractItems) != 0 {
		t.Fatalf("extract filter: got %d items; want 0", len(extractItems))
	}
}

func TestActivity_StateFilterComposesWithKind(t *testing.T) {
	s := testStore(t)

	// Enqueue two ingest jobs, finish one.
	j1, err := s.Enqueue("file:///a.pdf", "A")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Enqueue("file:///b.pdf", "B"); err != nil {
		t.Fatal(err)
	}
	// Mark job 1 as done.
	if err := s.completeJob(j1, 1, "", TokenSummary{}); err != nil {
		t.Fatal(err)
	}

	// All items: 2.
	all, err := s.Activity("", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Fatalf("got %d; want 2", len(all))
	}

	// Filter to done ingest: 1.
	doneItems, err := s.Activity("ingest", "done", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(doneItems) != 1 {
		t.Fatalf("done+ingest: got %d; want 1", len(doneItems))
	}
	if doneItems[0].ID != j1 {
		t.Errorf("done+ingest returned job %d; want %d", doneItems[0].ID, j1)
	}

	// Filter to pending ingest: 1 (the unfinished one).
	pendingItems, err := s.Activity("ingest", "pending", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(pendingItems) != 1 {
		t.Fatalf("pending+ingest: got %d; want 1", len(pendingItems))
	}
	if pendingItems[0].ID == j1 {
		t.Error("pending+ingest returned the finished job")
	}

	// Filter to done caption: 0 (no identity jobs).
	doneCaption, err := s.Activity("caption", "done", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(doneCaption) != 0 {
		t.Fatalf("done+caption: got %d; want 0", len(doneCaption))
	}
}

func TestBulkRetryFailedRequeuesEveryFailedJob(t *testing.T) {
	s := testStore(t)
	failed := make([]int64, 0, 2)
	for _, url := range []string{"file:///bad1.pdf", "file:///bad2.pdf"} {
		id, err := s.Enqueue(url, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.failJob(id, "boom", TokenSummary{}); err != nil {
			t.Fatal(err)
		}
		failed = append(failed, id)
	}
	pending, err := s.Enqueue("file:///later.txt", "")
	if err != nil {
		t.Fatal(err)
	}
	done, err := s.Enqueue("file:///good.txt", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.completeJob(done, 3, "offline", TokenSummary{}); err != nil {
		t.Fatal(err)
	}

	n, err := s.RetryFailedJobs()
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("RetryFailedJobs requeued %d, want 2", n)
	}

	jobs, err := s.Jobs("all", 100)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[int64]JobInfo{}
	for _, j := range jobs {
		byID[j.ID] = j
	}
	for _, id := range failed {
		j, ok := byID[id]
		if !ok || j.State != "pending" || j.Error != "" || j.Fragments != 0 {
			t.Fatalf("failed job %d = %+v (present=%v), want pending with error/fragments cleared", id, j, ok)
		}
	}
	// Only failed jobs move: the pending and done jobs are untouched.
	if byID[pending].State != "pending" {
		t.Fatalf("pending job state = %q, want pending", byID[pending].State)
	}
	if byID[done].State != "done" || byID[done].Fragments != 3 {
		t.Fatalf("done job = %+v, want done with 3 fragments (retry-failed must not re-run done)", byID[done])
	}

	// The feed shows their new state.
	errFeed, err := s.Activity("ingest", "error", 100)
	if err != nil || len(errFeed) != 0 {
		t.Fatalf("error feed = %v, %v; want empty", errFeed, err)
	}
	pendFeed, err := s.Activity("ingest", "pending", 100)
	if err != nil || len(pendFeed) != 3 {
		t.Fatalf("pending feed = %v, %v; want 3 (2 retried + 1 already pending)", pendFeed, err)
	}
}

func TestBulkDeleteDoneClearsRowsWithoutTouchingContent(t *testing.T) {
	s := testStore(t)
	// Indexed content for one of the done jobs' documents.
	if err := s.Ingest(context.Background(), Document{
		Path:      "file:///good.txt",
		Title:     "Good",
		Fragments: []Fragment{{Page: 0, Ord: 0, Text: "the done document stays searchable"}},
	}); err != nil {
		t.Fatal(err)
	}
	doneIDs := []int64{}
	for _, url := range []string{"file:///good.txt", "file:///also-good.txt"} {
		id, err := s.Enqueue(url, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.completeJob(id, 1, "offline", TokenSummary{}); err != nil {
			t.Fatal(err)
		}
		doneIDs = append(doneIDs, id)
	}
	// A stage row on a done job: it must not be orphaned by the bulk delete.
	if _, err := s.db.Exec(`INSERT INTO job_stages(job_id, seq, name, engine, state, detail, at) VALUES(?, 1, 'fetch', '', 'done', '', 0)`, doneIDs[0]); err != nil {
		t.Fatal(err)
	}
	failed, err := s.Enqueue("file:///bad.pdf", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.failJob(failed, "boom", TokenSummary{}); err != nil {
		t.Fatal(err)
	}
	pending, err := s.Enqueue("file:///later.txt", "")
	if err != nil {
		t.Fatal(err)
	}

	n, err := s.DeleteDoneJobs()
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("DeleteDoneJobs removed %d, want 2", n)
	}

	jobs, err := s.Jobs("all", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 2 {
		t.Fatalf("jobs left = %v, want only the errored and pending jobs", jobs)
	}
	for _, j := range jobs {
		if j.ID == doneIDs[0] || j.ID == doneIDs[1] {
			t.Fatalf("done job %d survived the bulk delete", j.ID)
		}
	}
	if byID := map[int64]bool{jobs[0].ID: true, jobs[1].ID: true}; !byID[failed] || !byID[pending] {
		t.Fatalf("non-done jobs disturbed: %v", jobs)
	}
	var stages int
	if err := s.db.QueryRow(`SELECT count(*) FROM job_stages WHERE job_id IN (?, ?)`, doneIDs[0], doneIDs[1]).Scan(&stages); err != nil {
		t.Fatal(err)
	}
	if stages != 0 {
		t.Fatalf("%d stage row(s) orphaned by the bulk delete", stages)
	}
	// The feed has no done rows left.
	doneFeed, err := s.Activity("ingest", "done", 100)
	if err != nil || len(doneFeed) != 0 {
		t.Fatalf("done feed = %v, %v; want empty", doneFeed, err)
	}

	// Indexed content is untouched: document and fragment survive.
	docs, err := s.Documents()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, d := range docs {
		if d.Path == "file:///good.txt" {
			found = true
		}
	}
	if !found {
		t.Fatalf("document vanished with its done job row: %v", docs)
	}
	var frags int
	if err := s.db.QueryRow(`SELECT count(*) FROM fragments f JOIN documents d ON d.id = f.doc_id WHERE d.path = 'file:///good.txt'`).Scan(&frags); err != nil {
		t.Fatal(err)
	}
	if frags != 1 {
		t.Fatalf("fragments for file:///good.txt = %d, want 1", frags)
	}
}

func TestBulkControlsActOnlyOnTheirOwnState(t *testing.T) {
	s := testStore(t)
	pending, err := s.Enqueue("file:///pending.txt", "")
	if err != nil {
		t.Fatal(err)
	}
	running, err := s.Enqueue("file:///running.txt", "")
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := s.ClaimNext()
	if err != nil || claimed == nil || claimed.ID != pending {
		t.Fatalf("ClaimNext = %+v, %v; want the pending job claimed", claimed, err)
	}
	// ClaimNext took the oldest; claim the second so both states are live.
	claimed, err = s.ClaimNext()
	if err != nil || claimed == nil || claimed.ID != running {
		t.Fatalf("second ClaimNext = %+v, %v; want the running job", claimed, err)
	}

	n, err := s.RetryFailedJobs()
	if err != nil || n != 0 {
		t.Fatalf("RetryFailedJobs = %d, %v; want 0 (nothing failed)", n, err)
	}
	n, err = s.DeleteDoneJobs()
	if err != nil || n != 0 {
		t.Fatalf("DeleteDoneJobs = %d, %v; want 0 (nothing done)", n, err)
	}

	jobs, err := s.Jobs("all", 100)
	if err != nil || len(jobs) != 2 {
		t.Fatalf("jobs = %v, %v; want both live jobs untouched", jobs, err)
	}
	for _, j := range jobs {
		if j.State != "running" {
			t.Fatalf("job %d state = %q, want running", j.ID, j.State)
		}
	}
}
