package scheduler

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lqvp/amdl_extend/internal/jobs"
	"github.com/lqvp/amdl_extend/internal/vendorclient"
	"github.com/lqvp/amdl_extend/internal/wrappers"
)

type fakeRipper struct {
	mu       sync.Mutex
	started  []vendorclient.RipRequest
	events   []vendorclient.RipEvent
	startErr error
}

func (fake *fakeRipper) StartRip(ctx context.Context, rip vendorclient.RipRequest) (string, error) {
	fake.mu.Lock()
	fake.started = append(fake.started, rip)
	fake.mu.Unlock()
	if fake.startErr != nil {
		return "", fake.startErr
	}
	return "rip-1", nil
}

func (fake *fakeRipper) CancelRip(ctx context.Context, ripID string) error { return nil }
func (fake *fakeRipper) Events(ctx context.Context, ripID string) (<-chan vendorclient.RipEvent, <-chan error, error) {
	events := make(chan vendorclient.RipEvent, len(fake.events))
	for _, event := range fake.events {
		events <- event
	}
	close(events)
	errs := make(chan error)
	close(errs)
	return events, errs, nil
}

func schedulerFixture(t *testing.T, readiness wrappers.Readiness, ripper *fakeRipper) (*Scheduler, *jobs.Store, int64) {
	t.Helper()
	store, err := jobs.Open(filepath.Join(t.TempDir(), "jobs.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	leaf := jobs.Leaf{AdamID: "a1", Title: "title", AlbumName: "album", ArtistName: "artist", Codec: "alac", Language: "ja", URL: "https://music.apple.com/jp/album/x/1?i=a1", Storefront: "jp"}
	result, err := store.CreateBatch("https://music.apple.com/jp/album/x/1", "album", []jobs.Leaf{leaf}, false)
	if err != nil || len(result.Created) != 1 {
		t.Fatalf("result=%#v err=%v", result, err)
	}
	scheduler := New(Options{
		Store: store, Ripper: ripper, Concurrency: 1,
		Readiness: func(context.Context) wrappers.Readiness { return readiness },
		Expand: func(ctx context.Context, parentURL, codec, language string) ([]jobs.Leaf, error) {
			leaf.Codec = codec
			leaf.Language = language
			return []jobs.Leaf{leaf}, nil
		},
	})
	return scheduler, store, result.Created[0]
}

func TestRunOnceCompletesAndWritesProgress(t *testing.T) {
	ripper := &fakeRipper{events: []vendorclient.RipEvent{
		{Type: "progress", RipID: "rip-1", AdamID: "a1", BytesDone: 1, BytesTotal: 2, Fraction: .5},
		{Type: "terminal", RipID: "rip-1", AdamID: "a1", Status: "done"},
	}}
	scheduler, store, jobID := schedulerFixture(t, wrappers.Readiness{Kind: "serving"}, ripper)
	ran, err := scheduler.RunOnce(context.Background())
	if err != nil || !ran {
		t.Fatalf("ran=%v err=%v", ran, err)
	}
	job, err := store.Get(jobID)
	if err != nil {
		t.Fatal(err)
	}
	if job.Status != "done" || job.Progress == nil || *job.Progress != .5 || job.BytesDone == nil || *job.BytesDone != 1 || job.FinishedAt == nil {
		t.Fatalf("job=%#v", job)
	}
	if len(ripper.started) != 1 || ripper.started[0].AdamID != "a1" {
		t.Fatalf("started=%#v", ripper.started)
	}
}

func TestNoAccountParksJobWithoutFailingIt(t *testing.T) {
	ripper := &fakeRipper{}
	scheduler, store, jobID := schedulerFixture(t, wrappers.Readiness{Kind: "no-account"}, ripper)
	ran, err := scheduler.RunOnce(context.Background())
	if err != nil || !ran {
		t.Fatalf("ran=%v err=%v", ran, err)
	}
	job, _ := store.Get(jobID)
	if job.Status != "waiting" || job.Error == nil || !strings.Contains(*job.Error, "Log in from the queue page") {
		t.Fatalf("job=%#v", job)
	}
	if len(ripper.started) != 0 {
		t.Fatalf("rip started while parked")
	}
}

func TestFilesystemDuplicateSkipsBeforeRipping(t *testing.T) {
	ripper := &fakeRipper{}
	scheduler, store, jobID := schedulerFixture(t, wrappers.Readiness{Kind: "serving"}, ripper)
	scheduler.duplicate = func(context.Context, jobs.Leaf) (string, bool, error) { return "duplicate:/library/album", true, nil }
	ran, err := scheduler.RunOnce(context.Background())
	if err != nil || !ran {
		t.Fatalf("ran=%v err=%v", ran, err)
	}
	job, _ := store.Get(jobID)
	if job.Status != "skipped" || job.SkipReason == nil || *job.SkipReason != "duplicate:/library/album" {
		t.Fatalf("job=%#v", job)
	}
	if len(ripper.started) != 0 {
		t.Fatalf("duplicate was ripped")
	}
}

func TestOrdinaryFailureDoesNotPark(t *testing.T) {
	ripper := &fakeRipper{events: []vendorclient.RipEvent{
		{Type: "terminal", RipID: "rip-1", AdamID: "a1", Status: "failed", Error: "catalogue exploded"},
	}}
	scheduler, store, jobID := schedulerFixture(t, wrappers.Readiness{Kind: "serving"}, ripper)
	ran, err := scheduler.RunOnce(context.Background())
	if err != nil || !ran {
		t.Fatalf("ran=%v err=%v", ran, err)
	}
	job, _ := store.Get(jobID)
	if job.Status != "failed" || job.Error == nil || !strings.Contains(*job.Error, "catalogue exploded") {
		t.Fatalf("job=%#v", job)
	}
}

func TestFailureDuringWrapperOutageParks(t *testing.T) {
	ripper := &fakeRipper{events: []vendorclient.RipEvent{
		{Type: "terminal", RipID: "rip-1", AdamID: "a1", Status: "failed", Error: "connection reset"},
	}}
	readiness := wrappers.Readiness{Kind: "serving"}
	store, err := jobs.Open(filepath.Join(t.TempDir(), "jobs.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	leaf := jobs.Leaf{AdamID: "a1", Codec: "alac", Language: "ja"}
	result, _ := store.CreateBatch("parent", "album", []jobs.Leaf{leaf}, false)
	scheduler := New(Options{
		Store: store, Ripper: ripper,
		Readiness: func(context.Context) wrappers.Readiness { return readiness },
		Expand:    func(context.Context, string, string, string) ([]jobs.Leaf, error) { return []jobs.Leaf{leaf}, nil },
	})
	// The pre-start observation is serving; the post-failure observation is down.
	calls := 0
	scheduler.readiness = func(context.Context) wrappers.Readiness {
		calls++
		if calls == 1 {
			return wrappers.Readiness{Kind: "serving"}
		}
		return wrappers.Readiness{Kind: "down"}
	}
	_, err = scheduler.RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	job, _ := store.Get(result.Created[0])
	if job.Status != "waiting" || job.Error == nil || !strings.Contains(*job.Error, "wrapper stopped serving") {
		t.Fatalf("job=%#v", job)
	}
}

func TestProgressCoalescing(t *testing.T) {
	ripper := &fakeRipper{events: []vendorclient.RipEvent{
		{Type: "progress", RipID: "rip-1", AdamID: "a1", BytesDone: 1, BytesTotal: 100, Fraction: .10},
		{Type: "progress", RipID: "rip-1", AdamID: "a1", BytesDone: 2, BytesTotal: 100, Fraction: .105},
		{Type: "terminal", RipID: "rip-1", AdamID: "a1", Status: "done"},
	}}
	scheduler, store, jobID := schedulerFixture(t, wrappers.Readiness{Kind: "serving"}, ripper)
	published := 0
	scheduler.hooks.PublishJob = func(int64) { published++ }
	_, err := scheduler.RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	job, _ := store.Get(jobID)
	if job.BytesDone == nil || *job.BytesDone != 1 {
		t.Fatalf("coalesced write was not first reading: %#v", job)
	}
	if published != 2 { // one progress write plus the terminal row
		t.Fatalf("published=%d", published)
	}
}

// legacyFixture creates a row without persisted leaf metadata, matching rows
// written before leaf persistence existed. Only those rows ever re-expand.
func legacyFixture(t *testing.T, readiness wrappers.Readiness, ripper *fakeRipper, parentType string) (*Scheduler, *jobs.Store, int64) {
	t.Helper()
	store, err := jobs.Open(filepath.Join(t.TempDir(), "jobs.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	parentURL := "https://music.apple.com/jp/album/x/1"
	if parentType == "artist" {
		parentURL = "https://music.apple.com/jp/artist/x/1"
	}
	leaf := jobs.Leaf{AdamID: "a1", Title: "title", AlbumName: "album", ArtistName: "artist", Codec: "alac", Language: "ja", URL: "https://music.apple.com/jp/album/x/1?i=a1", Storefront: "jp"}
	result, err := store.CreateBatch(parentURL, parentType, []jobs.Leaf{leaf}, false)
	if err != nil || len(result.Created) != 1 {
		t.Fatalf("result=%#v err=%v", result, err)
	}
	if err := store.StripLeafMetadata(result.Created[0]); err != nil {
		t.Fatal(err)
	}
	scheduler := New(Options{
		Store: store, Ripper: ripper, Concurrency: 1,
		Readiness: func(context.Context) wrappers.Readiness { return readiness },
		Expand: func(ctx context.Context, parentURL, codec, language string) ([]jobs.Leaf, error) {
			leaf.Codec = codec
			leaf.Language = language
			return []jobs.Leaf{leaf}, nil
		},
	})
	return scheduler, store, result.Created[0]
}

func TestExpansionFailureIsJobFailure(t *testing.T) {
	ripper := &fakeRipper{}
	scheduler, store, jobID := legacyFixture(t, wrappers.Readiness{Kind: "serving"}, ripper, "album")
	scheduler.expand = func(context.Context, string, string, string) ([]jobs.Leaf, error) {
		return nil, errors.New("catalogue unavailable")
	}
	_, err := scheduler.RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	job, _ := store.Get(jobID)
	if job.Status != "failed" || job.Error == nil || !strings.Contains(*job.Error, "catalogue unavailable") {
		t.Fatalf("job=%#v", job)
	}
}

func TestPersistedLeafSkipsExpansion(t *testing.T) {
	ripper := &fakeRipper{events: []vendorclient.RipEvent{
		{Type: "terminal", RipID: "rip-1", AdamID: "a1", Status: "done"},
	}}
	scheduler, store, jobID := schedulerFixture(t, wrappers.Readiness{Kind: "serving"}, ripper)
	scheduler.expand = func(context.Context, string, string, string) ([]jobs.Leaf, error) {
		return nil, errors.New("expansion must not run for a row with a persisted leaf")
	}
	if _, err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	job, _ := store.Get(jobID)
	if job.Status != "done" {
		t.Fatalf("job=%#v", job)
	}
	if len(ripper.started) != 1 || ripper.started[0].AlbumName != "album" || ripper.started[0].ArtistName != "artist" {
		t.Fatalf("started=%#v", ripper.started)
	}
}

func TestArtistFallbackFetchesSongWhenExpansionDropsTrack(t *testing.T) {
	ripper := &fakeRipper{events: []vendorclient.RipEvent{
		{Type: "terminal", RipID: "rip-1", AdamID: "a1", Status: "done"},
	}}
	scheduler, store, jobID := legacyFixture(t, wrappers.Readiness{Kind: "serving"}, ripper, "artist")
	songLeaf := jobs.Leaf{AdamID: "a1", Title: "title", AlbumName: "album", ArtistName: "artist", Codec: "alac", Language: "ja", URL: "https://music.apple.com/jp/song/a1", Storefront: "jp"}
	artistExpanded := false
	scheduler.expand = func(_ context.Context, parentURL, codec, language string) ([]jobs.Leaf, error) {
		if strings.Contains(parentURL, "/song/") {
			songLeaf.Codec = codec
			songLeaf.Language = language
			return []jobs.Leaf{songLeaf}, nil
		}
		// Artist rows must never pay for a parent re-expansion: the walk is
		// lossy at catalogue scale and the song lookup answers everything.
		artistExpanded = true
		return []jobs.Leaf{}, nil
	}
	if _, err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if artistExpanded {
		t.Fatal("a legacy artist row still paid for a parent expansion")
	}
	job, _ := store.Get(jobID)
	if job.Status != "done" {
		t.Fatalf("job=%#v", job)
	}
	if len(ripper.started) != 1 || ripper.started[0].AdamID != "a1" {
		t.Fatalf("started=%#v", ripper.started)
	}
	restored, _ := store.Get(jobID)
	if restored.AlbumName == nil || *restored.AlbumName != "album" {
		t.Fatalf("metadata was not persisted by the fallback: %#v", restored)
	}
}

func TestPlaylistKeepsStaleProtection(t *testing.T) {
	ripper := &fakeRipper{}
	scheduler, store, jobID := legacyFixture(t, wrappers.Readiness{Kind: "serving"}, ripper, "playlist")
	scheduler.expand = func(context.Context, string, string, string) ([]jobs.Leaf, error) {
		return []jobs.Leaf{}, nil
	}
	if _, err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	job, _ := store.Get(jobID)
	if job.Status != "failed" || job.Error == nil || !strings.Contains(*job.Error, "no longer lists") {
		t.Fatalf("job=%#v", job)
	}
	if len(ripper.started) != 0 {
		t.Fatalf("started=%#v", ripper.started)
	}
}

func TestControlLoopResumesWaitingOnlyAfterStableRecovery(t *testing.T) {
	ripper := &fakeRipper{}
	scheduler, store, jobID := schedulerFixture(t, wrappers.Readiness{Kind: "no-account"}, ripper)
	_, err := scheduler.RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	job, _ := store.Get(jobID)
	if job.Status != "waiting" {
		t.Fatalf("job=%#v", job)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	scheduler.readiness = func(context.Context) wrappers.Readiness { return wrappers.Readiness{Kind: "serving"} }
	go scheduler.controlLoop(ctx)
	time.Sleep(2400 * time.Millisecond)
	cancel()
	job, _ = store.Get(jobID)
	if job.Status != "queued" {
		t.Fatalf("job=%#v", job)
	}
}

func TestSameAdamIsDeferredWhileAlreadyInFlight(t *testing.T) {
	ripper := &fakeRipper{events: []vendorclient.RipEvent{
		{Type: "terminal", RipID: "rip-1", AdamID: "a1", Status: "done"},
	}}
	scheduler, store, jobID := schedulerFixture(t, wrappers.Readiness{Kind: "serving"}, ripper)
	if !scheduler.reserveOrDecline(999, "a1") {
		t.Fatal("reservation declined")
	}
	ran, err := scheduler.RunOnce(context.Background())
	if err != nil || !ran {
		t.Fatalf("ran=%v err=%v", ran, err)
	}
	job, _ := store.Get(jobID)
	if job.Status != "queued" || len(ripper.started) != 0 {
		t.Fatalf("job=%#v started=%#v", job, ripper.started)
	}
	scheduler.unregisterInFlight("a1")
	ran, err = scheduler.RunOnce(context.Background())
	if err != nil || !ran {
		t.Fatalf("second ran=%v err=%v", ran, err)
	}
	job, _ = store.Get(jobID)
	if job.Status != "done" || len(ripper.started) != 1 {
		t.Fatalf("job=%#v started=%#v", job, ripper.started)
	}
}

func TestReserveOrDeclineIsAtomicAndReleased(t *testing.T) {
	ripper := &fakeRipper{}
	scheduler, _, _ := schedulerFixture(t, wrappers.Readiness{Kind: "serving"}, ripper)
	if !scheduler.reserveOrDecline(1, "a1") {
		t.Fatal("first reservation declined")
	}
	if scheduler.reserveOrDecline(2, "a1") {
		t.Fatal("second reservation admitted")
	}
	scheduler.unregisterInFlight("a1")
	if !scheduler.reserveOrDecline(2, "a1") {
		t.Fatal("deferred job was not released")
	}
}

func TestCancelledWorkerDoesNotClaimOrFailANewJob(t *testing.T) {
	ripper := &fakeRipper{}
	scheduler, store, jobID := schedulerFixture(t, wrappers.Readiness{Kind: "serving"}, ripper)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := scheduler.worker(ctx); err != nil {
		t.Fatal(err)
	}
	job, _ := store.Get(jobID)
	if job.Status != "queued" || len(ripper.started) != 0 {
		t.Fatalf("job=%#v started=%#v", job, ripper.started)
	}
}

func TestRememberedLeafWinsOverStaleParentExpansion(t *testing.T) {
	ripper := &fakeRipper{events: []vendorclient.RipEvent{{Type: "terminal", RipID: "rip-1", AdamID: "a1", Status: "done"}}}
	scheduler, _, jobID := schedulerFixture(t, wrappers.Readiness{Kind: "serving"}, ripper)
	fresh := jobs.Leaf{AdamID: "a1", Title: "newly added", Codec: "alac", Language: "ja", URL: "fresh", Storefront: "jp"}
	if err := scheduler.RememberLeaves([]jobs.Leaf{fresh}, []int64{jobID}); err != nil {
		t.Fatal(err)
	}
	scheduler.expand = func(context.Context, string, string, string) ([]jobs.Leaf, error) {
		return nil, errors.New("stale expansion must not be used")
	}
	ran, err := scheduler.RunOnce(context.Background())
	if err != nil || !ran {
		t.Fatalf("ran=%v err=%v", ran, err)
	}
	if len(ripper.started) != 1 || ripper.started[0].Title != "newly added" {
		t.Fatalf("started=%#v", ripper.started)
	}
}

func TestAnnounceIfIdleInvokesQueueIdleHook(t *testing.T) {
	store, err := jobs.Open(filepath.Join(t.TempDir(), "jobs.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	called := false
	scheduler := New(Options{
		Store: store, Ripper: &fakeRipper{},
		Hooks: Hooks{QueueIdle: func() { called = true }},
	})
	if err := scheduler.AnnounceIfIdle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("idle queue did not invoke the pass boundary hook")
	}
}

type fakeSweepChecker struct {
	reason string
	dup    bool
	token  any
}

func (checker *fakeSweepChecker) Generation() any { return checker.token }
func (checker *fakeSweepChecker) Check(_ context.Context, _ jobs.Leaf) (string, bool) {
	return checker.reason, checker.dup
}

func TestSweepRowSkipsLibraryDuplicateWithoutWorker(t *testing.T) {
	ripper := &fakeRipper{}
	scheduler, store, jobID := legacyFixture(t, wrappers.Readiness{Kind: "serving"}, ripper, "artist")
	scheduler.sweeper = &fakeSweepChecker{reason: "duplicate:/library/album/title.m4a", dup: true, token: "scan-1"}
	state := &sweepState{}
	job, _ := store.Get(jobID)
	scheduler.sweepRow(context.Background(), *job, state)
	restored, _ := store.Get(jobID)
	if restored.Status != "skipped" {
		t.Fatalf("job=%#v", restored)
	}
	if restored.SkipReason == nil || *restored.SkipReason != "duplicate:/library/album/title.m4a" {
		t.Fatalf("job=%#v", restored)
	}
	if len(ripper.started) != 0 {
		t.Fatalf("a worker was spent on a swept row: %#v", ripper.started)
	}
}

func TestSweepRowPersistsLeafForNonDuplicate(t *testing.T) {
	ripper := &fakeRipper{}
	scheduler, store, jobID := legacyFixture(t, wrappers.Readiness{Kind: "serving"}, ripper, "artist")
	scheduler.sweeper = &fakeSweepChecker{token: "scan-1"}
	state := &sweepState{}
	job, _ := store.Get(jobID)
	scheduler.sweepRow(context.Background(), *job, state)
	restored, _ := store.Get(jobID)
	if restored.Status != "queued" {
		t.Fatalf("job=%#v", restored)
	}
	if restored.AlbumName == nil || *restored.AlbumName != "album" {
		t.Fatalf("leaf metadata was not persisted: %#v", restored)
	}
	if _, ok := restored.PersistedLeaf(); !ok {
		t.Fatalf("row still has no persisted leaf: %#v", restored)
	}
}

func TestSweepRowLeavesFailedLookupQueued(t *testing.T) {
	ripper := &fakeRipper{}
	scheduler, store, jobID := legacyFixture(t, wrappers.Readiness{Kind: "serving"}, ripper, "artist")
	scheduler.expand = func(_ context.Context, parentURL, codec, language string) ([]jobs.Leaf, error) {
		return nil, fmt.Errorf("catalogue is down")
	}
	scheduler.sweeper = &fakeSweepChecker{reason: "duplicate:x", dup: true, token: "scan-1"}
	state := &sweepState{}
	job, _ := store.Get(jobID)
	scheduler.sweepRow(context.Background(), *job, state)
	restored, _ := store.Get(jobID)
	if restored.Status != "queued" {
		t.Fatalf("job=%#v", restored)
	}
	if _, failed := state.failures.Load(jobID); !failed {
		t.Fatal("failure was not recorded for retry suppression")
	}
}

func TestSweepRowRechecksRowsSweptWhileScanWasCold(t *testing.T) {
	ripper := &fakeRipper{}
	scheduler, store, jobID := legacyFixture(t, wrappers.Readiness{Kind: "serving"}, ripper, "artist")
	checker := &fakeSweepChecker{token: nil}
	scheduler.sweeper = checker
	state := &sweepState{}
	job, _ := store.Get(jobID)

	// No scan yet: the row is resolved and checked but must not count as
	// checked, or the cold-scan pass would consume its one sweep.
	scheduler.sweepRow(context.Background(), *job, state)
	if _, marked := state.checked.Load(jobID); marked {
		t.Fatal("a row checked without a scan was marked as checked")
	}

	// The scan lands: the same row is checked again, now against a
	// generation, and a duplicate verdict skips it.
	checker.token = "scan-1"
	checker.reason = "duplicate:/library/album/title.m4a"
	checker.dup = true
	scheduler.sweepRow(context.Background(), *job, state)
	restored, _ := store.Get(jobID)
	if restored.Status != "skipped" {
		t.Fatalf("job=%#v", restored)
	}
}

func TestSweepRowSkipsRowAlreadyCheckedAgainstSameGeneration(t *testing.T) {
	ripper := &fakeRipper{}
	scheduler, store, jobID := legacyFixture(t, wrappers.Readiness{Kind: "serving"}, ripper, "artist")
	checker := &fakeSweepChecker{token: "scan-1"}
	scheduler.sweeper = checker
	state := &sweepState{}
	state.checked.Store(jobID, "scan-1")
	job, _ := store.Get(jobID)
	calls := 0
	scheduler.expand = func(_ context.Context, parentURL, codec, language string) ([]jobs.Leaf, error) {
		calls++
		return nil, fmt.Errorf("must not be called for an already-checked row")
	}
	scheduler.sweepRow(context.Background(), *job, state)
	if calls != 0 {
		t.Fatal("an already-checked row paid for another resolution")
	}
}
