package scheduler

import (
	"context"
	"errors"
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
	mu         sync.Mutex
	started    []vendorclient.RipRequest
	events     []vendorclient.RipEvent
	startErr   error
	streamKind string
	streamErr  error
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
func (fake *fakeRipper) StreamKind(ctx context.Context, adamID string) (string, error) {
	if fake.streamErr != nil {
		return "", fake.streamErr
	}
	if fake.streamKind != "" {
		return fake.streamKind, nil
	}
	return "hls", nil
}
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

func TestLegacyCodecFallbackRequiresObservedLegacyStream(t *testing.T) {
	ripper := &fakeRipper{streamKind: "legacy", events: []vendorclient.RipEvent{
		{Type: "terminal", RipID: "rip-1", AdamID: "a1", Status: "failed", Error: "Audio codec 'alac' not found"},
	}}
	scheduler, store, jobID := schedulerFixture(t, wrappers.Readiness{Kind: "serving"}, ripper)
	scheduler.codecFallback = true
	ran, err := scheduler.RunOnce(context.Background())
	if err != nil || !ran {
		t.Fatalf("ran=%v err=%v", ran, err)
	}
	job, _ := store.Get(jobID)
	if job.Status != "queued" || job.Codec != LegacyFallbackCodec || job.StartedAt != nil || job.Error != nil {
		t.Fatalf("job=%#v", job)
	}
}

func TestOrdinaryFailureDoesNotFallbackOrPark(t *testing.T) {
	ripper := &fakeRipper{events: []vendorclient.RipEvent{
		{Type: "terminal", RipID: "rip-1", AdamID: "a1", Status: "failed", Error: "catalogue exploded"},
	}}
	scheduler, store, jobID := schedulerFixture(t, wrappers.Readiness{Kind: "serving"}, ripper)
	scheduler.codecFallback = true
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

func TestExpansionFailureIsJobFailure(t *testing.T) {
	ripper := &fakeRipper{}
	scheduler, store, jobID := schedulerFixture(t, wrappers.Readiness{Kind: "serving"}, ripper)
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
