package jobs

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := Open(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func leaf(id, codec string) Leaf {
	return Leaf{AdamID: id, Title: "title " + id, Codec: codec, Language: "ja", URL: "https://music.apple.com/jp/song/" + id}
}

func createOne(t *testing.T, store *Store, id, codec string) int64 {
	t.Helper()
	result, err := store.CreateBatch("https://music.apple.com/jp/album/x", "album", []Leaf{leaf(id, codec)}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Created) != 1 {
		t.Fatalf("created = %#v", result)
	}
	return result.Created[0]
}

func TestCreateBatchDeduplicatesThroughPartialIndex(t *testing.T) {
	store := openTestStore(t)
	first := createOne(t, store, "1", "alac")
	result, err := store.CreateBatch("https://music.apple.com/jp/album/x", "album", []Leaf{leaf("1", "alac"), leaf("1", "aac"), leaf("1", "alac")}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Created) != 1 || len(result.Deduplicated) != 2 {
		t.Fatalf("result = %#v", result)
	}
	if result.Deduplicated[0] != first || result.Deduplicated[1] != first {
		t.Fatalf("deduplicated holders = %#v, first %d", result.Deduplicated, first)
	}
	if err := store.Mark(first, "done", nil); err != nil {
		t.Fatal(err)
	}
	result, err = store.CreateBatch("https://music.apple.com/jp/album/x", "album", []Leaf{leaf("1", "alac")}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Created) != 1 {
		t.Fatalf("terminal status did not free dedupe slot: %#v", result)
	}
}

func TestDeduplicatedNamesActiveHolderNotFinishedOldest(t *testing.T) {
	store := openTestStore(t)
	first := createOne(t, store, "1", "alac")
	if err := store.Mark(first, "done", nil); err != nil {
		t.Fatal(err)
	}
	second := createOne(t, store, "1", "alac")
	result, err := store.CreateBatch("https://music.apple.com/jp/album/x", "album", []Leaf{leaf("1", "alac")}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Deduplicated) != 1 || result.Deduplicated[0] != second {
		t.Fatalf("holder = %#v, want active %d not finished %d", result.Deduplicated, second, first)
	}
}

func TestBatchRefusedKeepsPartialResult(t *testing.T) {
	store := openTestStore(t)
	bad := leaf("bad", "alac")
	bad.Codec = " "
	_, err := store.CreateBatch("https://music.apple.com/jp/album/x", "album", []Leaf{leaf("good", "alac"), bad, leaf("after", "alac")}, false)
	var refused *BatchRefused
	if !errors.As(err, &refused) {
		t.Fatalf("error = %T %v", err, err)
	}
	if len(refused.Result.Created) != 1 {
		t.Fatalf("partial result = %#v", refused.Result)
	}
	counts, err := store.Counts()
	if err != nil {
		t.Fatal(err)
	}
	if counts["total"] != 1 {
		t.Fatalf("counts = %#v", counts)
	}
}

func TestClaimNextIsOldestAndClearsError(t *testing.T) {
	store := openTestStore(t)
	first := createOne(t, store, "1", "alac")
	second := createOne(t, store, "2", "alac")
	if err := store.Mark(first, "queued", map[string]any{"error": "old"}); err != nil {
		t.Fatal(err)
	}
	claimed, err := store.ClaimNext()
	if err != nil {
		t.Fatal(err)
	}
	if claimed == nil || claimed.ID != first || claimed.Status != "running" || claimed.StartedAt == nil || claimed.Error != nil {
		t.Fatalf("claimed = %#v", claimed)
	}
	again, err := store.ClaimNext()
	if err != nil {
		t.Fatal(err)
	}
	if again == nil || again.ID != second {
		t.Fatalf("second claim = %#v", again)
	}
}

func TestClaimNextHonoursExclusions(t *testing.T) {
	store := openTestStore(t)
	first := createOne(t, store, "1", "alac")
	second := createOne(t, store, "2", "alac")
	claimed, err := store.ClaimNext(first)
	if err != nil {
		t.Fatal(err)
	}
	if claimed == nil || claimed.ID != second {
		t.Fatalf("claimed = %#v", claimed)
	}
}

func TestConcurrentClaimsAreExclusive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.db")
	setup, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ids := make(map[int64]bool)
	for index := 0; index < 12; index++ {
		ids[int64(index)] = true
		createOne(t, setup, fmt.Sprintf("track-%d", index), "alac")
	}
	_ = setup.Close()

	claimed := make(chan int64, 12)
	var wg sync.WaitGroup
	for worker := 0; worker < 12; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			store, err := Open(path)
			if err != nil {
				t.Error(err)
				return
			}
			defer store.Close()
			job, err := store.ClaimNext()
			if err != nil {
				t.Error(err)
				return
			}
			if job != nil {
				claimed <- job.ID
			}
		}()
	}
	wg.Wait()
	close(claimed)
	seen := make(map[int64]bool)
	for id := range claimed {
		if seen[id] {
			t.Fatalf("job %d claimed twice", id)
		}
		seen[id] = true
	}
	if len(seen) != 12 {
		t.Fatalf("claimed %d jobs, want 12", len(seen))
	}
}

func TestMarkTransitionGuardAndFields(t *testing.T) {
	store := openTestStore(t)
	id := createOne(t, store, "1", "alac")
	if err := store.Mark(id, "done", map[string]any{"progress": 1.0}); err != nil {
		t.Fatal(err)
	}
	if err := store.Mark(id, "running", nil); err == nil {
		t.Fatal("terminal job revived as running")
	} else {
		var transition *IllegalTransition
		if !errors.As(err, &transition) {
			t.Fatalf("error = %T %v", err, err)
		}
	}
	if err := store.Mark(id, "queued", nil); err != nil {
		t.Fatalf("terminal -> queued retry rejected: %v", err)
	}
	job, err := store.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	if job.Status != "queued" || job.FinishedAt != nil {
		t.Fatalf("job = %#v", job)
	}
	if err := store.Mark(id, "queued", map[string]any{"started_at": "x"}); err == nil {
		t.Fatal("unmarkable field accepted")
	}
	if err := store.Mark(999, "queued", nil); err == nil {
		t.Fatal("missing job accepted")
	} else {
		var missing *NotFound
		if !errors.As(err, &missing) {
			t.Fatalf("error = %T %v", err, err)
		}
	}
}

func TestResumeSwitchAndRecover(t *testing.T) {
	store := openTestStore(t)
	waiting := createOne(t, store, "waiting", "alac")
	running := createOne(t, store, "running", "alac")
	if err := store.Mark(waiting, "waiting", map[string]any{"error": "wrapper"}); err != nil {
		t.Fatal(err)
	}
	claimed, err := store.ClaimNext()
	if err != nil {
		t.Fatal(err)
	}
	if claimed == nil || claimed.ID != running {
		t.Fatalf("claimed = %#v", claimed)
	}
	resumed, err := store.ResumeWaiting()
	if err != nil || resumed != 1 {
		t.Fatalf("resumed = %d, %v", resumed, err)
	}
	job, err := store.Get(waiting)
	if err != nil {
		t.Fatal(err)
	}
	if job.Status != "queued" || job.Error == nil {
		t.Fatalf("resume cleared error or did not move: %#v", job)
	}
	if err := store.SwitchCodec(running, "aac-legacy"); err != nil {
		t.Fatal(err)
	}
	job, err = store.Get(running)
	if err != nil {
		t.Fatal(err)
	}
	if job.Status != "queued" || job.Codec != "aac-legacy" || job.StartedAt != nil {
		t.Fatalf("switched job = %#v", job)
	}
	other := createOne(t, store, "other", "alac")
	claimedOther, err := store.ClaimNext(waiting, running)
	if err != nil {
		t.Fatal(err)
	}
	if claimedOther == nil || claimedOther.ID != other {
		t.Fatalf("claimed other = %#v", claimedOther)
	}
	recovered, err := store.RecoverInterrupted()
	if err != nil || recovered != 1 {
		t.Fatalf("recovered = %d, %v", recovered, err)
	}
	job, err = store.Get(other)
	if err != nil {
		t.Fatal(err)
	}
	if job.Status != "waiting" || job.StartedAt != nil {
		t.Fatalf("recovered job = %#v", job)
	}
}

func TestCancelRequeueAndDelete(t *testing.T) {
	store := openTestStore(t)
	first := createOne(t, store, "1", "alac")
	second := createOne(t, store, "2", "alac")
	cancel, err := store.CancelPending("https://music.apple.com/jp/album/x")
	if err != nil {
		t.Fatal(err)
	}
	if len(cancel.Cancelled) != 2 || len(cancel.Refused) != 0 {
		t.Fatalf("cancel = %#v", cancel)
	}
	requeue, err := store.Requeue([]string{"cancelled"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(requeue.Requeued) != 2 || len(requeue.Refused) != 0 {
		t.Fatalf("requeue = %#v", requeue)
	}
	if err := store.Mark(first, "done", nil); err != nil {
		t.Fatal(err)
	}
	deleted, err := store.DeleteFinished(nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(deleted) != 1 || deleted[0] != first {
		t.Fatalf("deleted = %#v", deleted)
	}
	deleted, err = store.DeletePending()
	if err != nil {
		t.Fatal(err)
	}
	if len(deleted) != 1 || deleted[0] != second {
		t.Fatalf("pending deleted = %#v", deleted)
	}
}

func TestQueueWindowAndPages(t *testing.T) {
	store := openTestStore(t)
	for index := 0; index < 4; index++ {
		id := createOne(t, store, fmt.Sprintf("active-%d", index), "alac")
		if index < 2 {
			if err := store.Mark(id, "done", nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	window, err := store.QueueWindow(1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if window["active_has_more"] != true || window["history_has_more"] != true {
		t.Fatalf("window = %#v", window)
	}
	if window["active_after_id"] == nil || window["history_before_id"] == nil {
		t.Fatalf("cursors missing: %#v", window)
	}
	jobs := window["jobs"].([]Job)
	if len(jobs) != 2 {
		t.Fatalf("window jobs = %#v", jobs)
	}
	active, err := store.ActivePage(nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	if active["has_more"] != true || len(active["jobs"].([]Job)) != 1 {
		t.Fatalf("active page = %#v", active)
	}
	history, err := store.HistoryPage(nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	if history["has_more"] != true || len(history["jobs"].([]Job)) != 1 {
		t.Fatalf("history page = %#v", history)
	}
}

func TestStatsShapeAndSetDurations(t *testing.T) {
	store := openTestStore(t)
	id := createOne(t, store, "1", "alac")
	duration := int64(180000)
	if err := store.SetDuration(id, &duration); err != nil {
		t.Fatal(err)
	}
	job, err := store.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	if job.DurationMS == nil || *job.DurationMS != duration || job.EstimatedBytes() == nil {
		t.Fatalf("job = %#v", job)
	}
	if err := store.Mark(id, "done", nil); err != nil {
		t.Fatal(err)
	}
	stats, err := store.Stats()
	if err != nil {
		t.Fatal(err)
	}
	counts := stats["counts"].(map[string]int64)
	throughput := stats["throughput"].(map[string]int64)
	series := stats["per_minute"].([]map[string]any)
	if counts["done"] != 1 || throughput["done_1m"] != 1 || len(series) != 30 {
		t.Fatalf("stats = %#v", stats)
	}
}

func TestExistingDatabaseGainsDurationColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE job (
		id INTEGER PRIMARY KEY, url TEXT NOT NULL, url_type TEXT NOT NULL, adam_id TEXT,
		title TEXT, codec TEXT NOT NULL, language TEXT, force INTEGER NOT NULL DEFAULT 0,
		status TEXT NOT NULL, skip_reason TEXT, parent_id INTEGER REFERENCES job(id),
		progress REAL, bytes_done INTEGER, bytes_total INTEGER, error TEXT,
		created_at TEXT NOT NULL, started_at TEXT, finished_at TEXT
	)`)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	id := createOne(t, store, "1", "alac")
	duration := int64(1000)
	if err := store.SetDuration(id, &duration); err != nil {
		t.Fatal(err)
	}
	job, err := store.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	if job.DurationMS == nil || *job.DurationMS != duration {
		t.Fatalf("duration migration failed: %#v", job)
	}
}

func TestExportRowsSeparatesQueueAndHistory(t *testing.T) {
	store := openTestStore(t)
	active := createOne(t, store, "active", "alac")
	finished := createOne(t, store, "finished", "alac")
	if err := store.Mark(finished, "done", nil); err != nil {
		t.Fatal(err)
	}
	queue, err := store.ExportRows("queue")
	if err != nil {
		t.Fatal(err)
	}
	history, err := store.ExportRows("history")
	if err != nil {
		t.Fatal(err)
	}
	if len(queue) != 1 || queue[0].ID != active || len(history) != 1 || history[0].ID != finished {
		t.Fatalf("queue=%#v history=%#v", queue, history)
	}
}

func TestListValidationAndFilters(t *testing.T) {
	store := openTestStore(t)
	id := createOne(t, store, "1", "alac")
	status := "queued"
	parentURL := "https://music.apple.com/jp/album/x"
	jobs, err := store.List(&status, nil, &parentURL)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].ID != id {
		t.Fatalf("jobs = %#v", jobs)
	}
	blank := " "
	if _, err := store.List(nil, nil, &blank); err == nil {
		t.Fatal("blank parent accepted")
	}
	bad := "bogus"
	if _, err := store.List(&bad, nil, nil); err == nil {
		t.Fatal("bad status accepted")
	}
}

func TestSetDurationsBackfillsOnceAndIndexExists(t *testing.T) {
	store := openTestStore(t)
	parentURL := "https://music.apple.com/jp/album/x"
	result, err := store.CreateBatch(parentURL, "album", []Leaf{leaf("1", "alac"), leaf("2", "alac")}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Created) != 2 {
		t.Fatalf("created = %#v", result)
	}
	updated, err := store.SetDurations(parentURL, map[string]int64{"1": 1000, "2": 2000, "": 3000, "3": 0})
	if err != nil {
		t.Fatal(err)
	}
	if updated != 2 {
		t.Fatalf("updated = %d", updated)
	}
	updated, err = store.SetDurations(parentURL, map[string]int64{"1": 1000, "2": 2000})
	if err != nil {
		t.Fatal(err)
	}
	if updated != 0 {
		t.Fatalf("second update = %d", updated)
	}
	for index, jobID := range result.Created {
		job, err := store.Get(jobID)
		if err != nil {
			t.Fatal(err)
		}
		want := int64((index + 1) * 1000)
		if job.DurationMS == nil || *job.DurationMS != want {
			t.Fatalf("job = %#v", job)
		}
	}
	var indexName string
	if err := store.db.QueryRow("SELECT name FROM sqlite_master WHERE type = 'index' AND name = 'job_url_adam'").Scan(&indexName); err != nil {
		t.Fatal(err)
	}
}
