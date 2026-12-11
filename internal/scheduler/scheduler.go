// Package scheduler owns queue claiming, parking, progress coalescing and
// drain semantics around the vendor adapter client.
package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/lqvp/amdl_extend/internal/jobs"
	"github.com/lqvp/amdl_extend/internal/vendorclient"
	"github.com/lqvp/amdl_extend/internal/wrappers"
)

const (
	IdlePoll             = 500 * time.Millisecond
	ReadinessPoll        = time.Second
	ResumeStable         = 2 * time.Second
	ProgressMinInterval  = 500 * time.Millisecond
	ProgressMinFraction  = 0.01
	DefaultDrainTimeout  = 300 * time.Second
	NotificationTimeout  = 5 * time.Second
	maxProgressSeenItems = 1024
	maxLeafItems         = 1024
	maxExpansionItems    = 16
)

type Ripper interface {
	StartRip(ctx context.Context, rip vendorclient.RipRequest) (string, error)
	CancelRip(ctx context.Context, ripID string) error
	Events(ctx context.Context, ripID string) (<-chan vendorclient.RipEvent, <-chan error, error)
}

type ExpandFunc func(ctx context.Context, parentURL, codec, language string) ([]jobs.Leaf, error)
type ReadinessProbe func(ctx context.Context) wrappers.Readiness
type DuplicateCheck func(ctx context.Context, leaf jobs.Leaf) (skipReason string, duplicate bool, err error)

type Hooks struct {
	PublishJob            func(jobID int64)
	PublishLog            func(line string)
	PublishPool           func(running, limit int)
	PublishWrapperProblem func(problem string)
	QueueIdle             func()
}

type Options struct {
	Store           *jobs.Store
	Ripper          Ripper
	Expand          ExpandFunc
	Readiness       ReadinessProbe
	Duplicate       DuplicateCheck
	Concurrency     int
	DrainTimeout    time.Duration
	NotificationURL string
	Hooks           Hooks
	// Sweeper is the non-blocking duplicate check the queue sweeper uses on
	// rows it resolves itself. Nil disables sweeping.
	Sweeper          SweepChecker
	SweepConcurrency int
}

// SweepChecker is the sweeper's view of the library scan. Generation
// identifies the snapshot the next Check would answer from -- any comparable
// token, nil while no scan exists. Rows checked against one generation are
// checked again once it changes, because a growing library can turn a miss
// into a duplicate.
type SweepChecker interface {
	Generation() any
	Check(ctx context.Context, leaf jobs.Leaf) (skipReason string, duplicate bool)
}

type Scheduler struct {
	store            *jobs.Store
	ripper           Ripper
	expand           ExpandFunc
	readiness        ReadinessProbe
	duplicate        DuplicateCheck
	sweeper          SweepChecker
	sweepConcurrency int
	concurrency      int
	drainTimeout     time.Duration
	notificationURL  string
	hooks            Hooks

	mu               sync.Mutex
	paused           bool
	stopping         bool
	runCancel        context.CancelFunc
	inFlight         map[string]int64
	declined         map[int64]string
	progressSeen     map[int64]progressSeen
	leaves           map[int64]jobs.Leaf
	leafOrder        []int64
	expansions       map[expansionKey]*expansionCall
	expansionOrder   []expansionKey
	durationsWritten map[expansionKey]bool
}

type progressSeen struct {
	fraction float64
	at       time.Time
}

type expansionKey struct {
	parentURL string
	codec     string
	language  string
}

type expansionCall struct {
	done          chan struct{}
	leaves        []jobs.Leaf
	err           error
	baselineJobID int64
}

func New(options Options) *Scheduler {
	if options.Concurrency < 1 {
		options.Concurrency = 4
	}
	if options.DrainTimeout <= 0 {
		options.DrainTimeout = DefaultDrainTimeout
	}
	if options.Readiness == nil {
		options.Readiness = func(context.Context) wrappers.Readiness { return wrappers.Readiness{Kind: "serving"} }
	}
	if options.Duplicate == nil {
		options.Duplicate = func(context.Context, jobs.Leaf) (string, bool, error) { return "", false, nil }
	}
	if options.SweepConcurrency < 1 {
		options.SweepConcurrency = 2
	}
	return &Scheduler{
		store: options.Store, ripper: options.Ripper, expand: options.Expand,
		readiness: options.Readiness, duplicate: options.Duplicate,
		sweeper: options.Sweeper, sweepConcurrency: options.SweepConcurrency,
		concurrency:  options.Concurrency,
		drainTimeout: options.DrainTimeout, notificationURL: options.NotificationURL,
		hooks: options.Hooks, inFlight: map[string]int64{}, declined: map[int64]string{}, progressSeen: map[int64]progressSeen{},
		leaves: map[int64]jobs.Leaf{}, expansions: map[expansionKey]*expansionCall{}, durationsWritten: map[expansionKey]bool{},
	}
}

func (scheduler *Scheduler) PoolStatus() (running, limit int) {
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	return len(scheduler.inFlight), scheduler.concurrency
}

func (scheduler *Scheduler) SetPaused(paused bool) {
	scheduler.mu.Lock()
	scheduler.paused = paused
	scheduler.mu.Unlock()
}

func (scheduler *Scheduler) Stop() {
	scheduler.mu.Lock()
	scheduler.stopping = true
	scheduler.mu.Unlock()
}

func (scheduler *Scheduler) stopped() bool {
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	return scheduler.stopping
}

func (scheduler *Scheduler) isPaused() bool {
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	return scheduler.paused
}

func (scheduler *Scheduler) publishPool() {
	if scheduler.hooks.PublishPool == nil {
		return
	}
	scheduler.mu.Lock()
	running := len(scheduler.inFlight)
	scheduler.mu.Unlock()
	scheduler.hooks.PublishPool(running, scheduler.concurrency)
}

func (scheduler *Scheduler) publishLog(line string) {
	if scheduler.hooks.PublishLog != nil {
		scheduler.hooks.PublishLog(line)
	}
}

func (scheduler *Scheduler) publishJob(jobID int64) {
	if scheduler.hooks.PublishJob != nil {
		scheduler.hooks.PublishJob(jobID)
	}
}

func (scheduler *Scheduler) mark(jobID int64, status string, fields map[string]any) error {
	err := scheduler.store.Mark(jobID, status, fields)
	if err == nil {
		scheduler.publishJob(jobID)
	}
	return err
}

func (scheduler *Scheduler) Run(ctx context.Context) error {
	runCtx, cancelRun := context.WithCancel(ctx)
	scheduler.mu.Lock()
	scheduler.runCancel = cancelRun
	scheduler.mu.Unlock()
	defer func() {
		scheduler.mu.Lock()
		scheduler.runCancel = nil
		scheduler.mu.Unlock()
		cancelRun()
	}()
	controlCtx, stopControl := context.WithCancel(runCtx)
	defer stopControl()
	var control sync.WaitGroup
	control.Add(1)
	go func() {
		defer control.Done()
		scheduler.controlLoop(controlCtx)
	}()
	if scheduler.sweeper != nil {
		control.Add(1)
		go func() {
			defer control.Done()
			scheduler.sweepLoop(controlCtx)
		}()
	}
	workers := make([]chan error, scheduler.concurrency)
	for index := 0; index < scheduler.concurrency; index++ {
		workers[index] = make(chan error, 1)
		go func(result chan error) {
			result <- scheduler.worker(runCtx)
		}(workers[index])
	}
	var result error
	for _, worker := range workers {
		if err := <-worker; err != nil && result == nil {
			result = err
		}
	}
	stopControl()
	control.Wait()
	return result
}

// StopAndDrain stops new claims, then waits for in-flight work. A drain timeout
// cancels the supplied context; jobs interrupted that way are marked cancelled.
func (scheduler *Scheduler) StopAndDrain(ctx context.Context) error {
	scheduler.Stop()
	done := make(chan struct{})
	go func() {
		for {
			scheduler.mu.Lock()
			remaining := len(scheduler.inFlight)
			scheduler.mu.Unlock()
			if remaining == 0 {
				close(done)
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	}()
	select {
	case <-done:
		return nil
	case <-time.After(scheduler.drainTimeout):
		scheduler.mu.Lock()
		cancel := scheduler.runCancel
		scheduler.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		// Cancellation is not complete until every worker has written its terminal
		// row. Returning earlier would leave `running` rows for boot-time recovery,
		// which the drain contract explicitly reserves for process interruption.
		<-done
		return fmt.Errorf("scheduler drain timed out after %s", scheduler.drainTimeout)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (scheduler *Scheduler) controlLoop(ctx context.Context) {
	readySince := time.Now().Add(-ResumeStable)
	announced := ""
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		actionable, err := scheduler.store.AnyWithStatus([]string{"queued", "waiting"})
		if err != nil || !actionable {
			if !scheduler.sleep(ctx, IdlePoll) {
				return
			}
			continue
		}
		readiness := scheduler.readiness(ctx)
		problem := readinessProblem(readiness)
		if problem != announced {
			announced = problem
			if scheduler.hooks.PublishWrapperProblem != nil {
				scheduler.hooks.PublishWrapperProblem(problem)
			}
		}
		if problem != "" {
			readySince = time.Time{}
			if !scheduler.sleep(ctx, ReadinessPoll) {
				return
			}
			continue
		}
		if readySince.IsZero() {
			readySince = time.Now()
		}
		if time.Since(readySince) >= ResumeStable {
			if resumed, err := scheduler.store.ResumeWaiting(); err == nil && resumed > 0 {
				scheduler.publishLog(fmt.Sprintf("the wrapper is serving again; %d parked job(s) requeued", resumed))
			}
		}
		if !scheduler.sleep(ctx, IdlePoll) {
			return
		}
	}
}

func (scheduler *Scheduler) sleep(ctx context.Context, duration time.Duration) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func readinessProblem(readiness wrappers.Readiness) string {
	switch readiness.Kind {
	case "serving":
		return ""
	case "no-account":
		return "no-account"
	case "fatal":
		return "fatal"
	case "unreachable":
		return "unreachable"
	default:
		return "unavailable"
	}
}

// RunOnce claims and executes at most one job. It is the synchronous boundary used
// by tests and one-shot callers; continuous operation uses Run.
func (scheduler *Scheduler) RunOnce(ctx context.Context) (bool, error) {
	if scheduler.isPaused() || scheduler.stopped() {
		return false, nil
	}
	job, err := scheduler.store.ClaimNext()
	if err != nil || job == nil {
		return false, err
	}
	adamID := adamID(job)
	if adamID != "" && !scheduler.reserveOrDecline(job.ID, adamID) {
		return true, scheduler.mark(job.ID, "queued", nil)
	}
	defer func() {
		scheduler.forgetLeaf(job.ID)
		if adamID != "" {
			scheduler.unregisterInFlight(adamID)
		}
	}()
	err = scheduler.execute(ctx, *job)
	if isCancellation(err) {
		_ = scheduler.mark(job.ID, "cancelled", map[string]any{"error": "the hub shut down while this was running"})
	}
	return true, err
}

func (scheduler *Scheduler) worker(ctx context.Context) error {
	for {
		if scheduler.isPaused() || scheduler.stopped() {
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(IdlePoll):
				continue
			}
		}
		if ctx.Err() != nil {
			return nil
		}
		excluded := scheduler.declinedIDs()
		job, err := scheduler.store.ClaimNext(excluded...)
		if err != nil {
			return err
		}
		if job == nil {
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(IdlePoll):
				continue
			}
		}
		adamID := adamID(job)
		if scheduler.isDeclined(job.ID) {
			_ = scheduler.mark(job.ID, "queued", nil)
			continue
		}
		if adamID != "" && !scheduler.reserveOrDecline(job.ID, adamID) {
			_ = scheduler.mark(job.ID, "queued", nil)
			continue
		}
		err = scheduler.execute(ctx, *job)
		scheduler.forgetLeaf(job.ID)
		if adamID != "" {
			scheduler.unregisterInFlight(adamID)
		}
		if err != nil {
			if isCancellation(err) {
				_ = scheduler.mark(job.ID, "cancelled", map[string]any{"error": "the hub shut down while this was running"})
				return err
			}
			// execute records the job outcome itself; an error here is diagnostic only.
			scheduler.publishLog(fmt.Sprintf("job #%d failed before completion: %v", job.ID, err))
		}
		_ = scheduler.AnnounceIfIdle(ctx)
	}
}

func adamID(job *jobs.Job) string {
	if job.AdamID == nil {
		return ""
	}
	return *job.AdamID
}

// reserveOrDecline atomically either reserves the adam_id or records this job as
// deferred behind the row already using it. Splitting those two operations is the
// race that lets two codecs enter upstream's adam_id-keyed task table together.
func (scheduler *Scheduler) reserveOrDecline(jobID int64, adamID string) bool {
	scheduler.mu.Lock()
	if _, exists := scheduler.inFlight[adamID]; exists {
		scheduler.declined[jobID] = adamID
		scheduler.mu.Unlock()
		return false
	}
	scheduler.inFlight[adamID] = jobID
	scheduler.mu.Unlock()
	scheduler.publishPool()
	return true
}

func (scheduler *Scheduler) isDeclined(jobID int64) bool {
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	_, ok := scheduler.declined[jobID]
	return ok
}

func (scheduler *Scheduler) declinedIDs() []int64 {
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	ids := make([]int64, 0, len(scheduler.declined))
	for jobID := range scheduler.declined {
		ids = append(ids, jobID)
	}
	return ids
}

func (scheduler *Scheduler) unregisterInFlight(adamID string) {
	scheduler.mu.Lock()
	delete(scheduler.inFlight, adamID)
	for jobID, declinedAdamID := range scheduler.declined {
		if declinedAdamID == adamID {
			delete(scheduler.declined, jobID)
		}
	}
	scheduler.mu.Unlock()
	scheduler.publishPool()
}

func (scheduler *Scheduler) execute(ctx context.Context, job jobs.Job) error {
	leaf, err := scheduler.leafFor(ctx, job)
	if err != nil {
		if isCancellation(err) {
			return err
		}
		message := fmt.Sprintf("adam_id=%s could not be expanded from %s any more: %v", adamID(&job), job.ParentURL, err)
		return scheduler.mark(job.ID, "failed", map[string]any{"error": message})
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !job.Force {
		skipReason, duplicate, err := scheduler.duplicate(ctx, *leaf)
		if err != nil {
			return scheduler.mark(job.ID, "failed", map[string]any{"error": err.Error()})
		}
		if duplicate {
			return scheduler.mark(job.ID, "skipped", map[string]any{"skip_reason": skipReason})
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	readiness := scheduler.readiness(ctx)
	if readiness.Kind != "serving" {
		return scheduler.park(job, fmt.Errorf("wrapper cannot serve"), readiness)
	}
	request := vendorclient.RipRequestForLeaf(*leaf, job.Force)
	ripID, err := scheduler.ripper.StartRip(ctx, request)
	if err != nil {
		return scheduler.handleFailure(ctx, job, err)
	}
	events, errs, err := scheduler.ripper.Events(ctx, ripID)
	if err != nil {
		return scheduler.handleFailure(ctx, job, err)
	}
	wrapperGuard := time.NewTicker(time.Second)
	defer wrapperGuard.Stop()
	for {
		select {
		case event, ok := <-events:
			if !ok {
				return scheduler.handleFailure(ctx, job, fmt.Errorf("vendor adapter closed the rip event stream before a terminal event"))
			}
			if event.Type == "progress" {
				scheduler.applyProgress(job.ID, event)
				continue
			}
			if event.Type != "terminal" {
				continue
			}
			switch event.Status {
			case "done", "already_exists":
				return scheduler.mark(job.ID, "done", nil)
			case "cancelled":
				return scheduler.mark(job.ID, "cancelled", map[string]any{"error": event.Error})
			case "failed":
				return scheduler.handleFailure(ctx, job, errors.New(event.Error))
			default:
				return scheduler.handleFailure(ctx, job, fmt.Errorf("vendor adapter returned unknown terminal status %q", event.Status))
			}
		case <-wrapperGuard.C:
			readiness := scheduler.readiness(ctx)
			if readiness.Kind == "down" || readiness.Kind == "unreachable" || readiness.Kind == "fatal" {
				_ = scheduler.ripper.CancelRip(context.Background(), ripID)
				return scheduler.park(job, fmt.Errorf("the wrapper became unavailable during this download (%s)", readiness.Kind), readiness)
			}
		case err, ok := <-errs:
			if !ok {
				errs = nil
				continue
			}
			if err != nil {
				return scheduler.handleFailure(ctx, job, err)
			}
		case <-ctx.Done():
			_ = scheduler.ripper.CancelRip(context.Background(), ripID)
			return ctx.Err()
		}
	}
}

func (scheduler *Scheduler) applyProgress(jobID int64, event vendorclient.RipEvent) {
	scheduler.mu.Lock()
	last, exists := scheduler.progressSeen[jobID]
	if exists && event.HasFraction() && time.Since(last.at) < ProgressMinInterval && abs(event.Fraction-last.fraction) < ProgressMinFraction {
		scheduler.mu.Unlock()
		return
	}
	scheduler.progressSeen[jobID] = progressSeen{fraction: event.Fraction, at: time.Now()}
	if len(scheduler.progressSeen) > maxProgressSeenItems {
		scheduler.progressSeen = map[int64]progressSeen{jobID: scheduler.progressSeen[jobID]}
	}
	scheduler.mu.Unlock()
	fields := map[string]any{"bytes_done": event.BytesDone}
	if event.HasFraction() {
		fields["progress"] = event.Fraction
	} else {
		fields["progress"] = nil
	}
	if event.HasBytesTotal() {
		fields["bytes_total"] = event.BytesTotal
	} else {
		fields["bytes_total"] = nil
	}
	if err := scheduler.store.Mark(jobID, "running", fields); err == nil {
		scheduler.publishJob(jobID)
	}
}

func isCancellation(err error) bool {
	return errors.Is(err, context.Canceled)
}

func abs(value float64) float64 {
	if value < 0 {
		return -value
	}
	return value
}

func (scheduler *Scheduler) handleFailure(ctx context.Context, job jobs.Job, cause error) error {
	if errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
		return cause
	}
	readiness := scheduler.readiness(ctx)
	if readiness.Kind != "serving" {
		return scheduler.park(job, cause, readiness)
	}
	return scheduler.mark(job.ID, "failed", map[string]any{"error": fmt.Sprintf("%v", cause)})
}

func (scheduler *Scheduler) park(job jobs.Job, cause error, readiness wrappers.Readiness) error {
	reason, detail := parkReason(readiness)
	messages := map[string]string{
		"no-account":  "the Apple account signed out while this was downloading: %v Log in from the queue page and it resumes from here.",
		"unavailable": "the wrapper stopped serving while this was downloading: %v This resumes on its own as soon as the wrapper is back.",
		"unreachable": "the check that says whether the wrapper can serve failed while this was downloading, so it is not known what the wrapper was doing: %s The download itself ended with %v",
		"fatal":       "the wrapper cannot serve until an Apple-side account condition is cleared: %s The download itself ended with %v",
	}
	var message string
	if reason == "unreachable" || reason == "fatal" {
		message = fmt.Sprintf(messages[reason], detail, cause)
	} else {
		message = fmt.Sprintf(messages[reason], cause)
	}
	return scheduler.mark(job.ID, "waiting", map[string]any{"error": message})
}

func parkReason(readiness wrappers.Readiness) (string, string) {
	switch readiness.Kind {
	case "serving":
		return "", ""
	case "unreachable":
		return "unreachable", readiness.Detail
	case "no-account":
		return "no-account", ""
	case "fatal":
		return "fatal", readiness.Detail
	default:
		return "unavailable", ""
	}
}

func (scheduler *Scheduler) leafFor(ctx context.Context, job jobs.Job) (*jobs.Leaf, error) {
	if leaf, ok := scheduler.rememberedLeaf(job.ID); ok && leaf.Codec == job.Codec {
		if job.DurationMS == nil && leaf.DurationMS != nil {
			_ = scheduler.store.SetDuration(job.ID, leaf.DurationMS)
		}
		return &leaf, nil
	}
	if leaf, ok := job.PersistedLeaf(); ok {
		scheduler.rememberLeaf(job.ID, *leaf)
		return leaf, nil
	}
	if scheduler.expand == nil {
		return nil, fmt.Errorf("no parent expansion function is configured")
	}
	// Artist rows never re-expand: the expansion is only a metadata source
	// for them (the stale-row protection exists for user-edited playlists),
	// Apple's artist-albums pagination is lossy at catalogue scale, and a
	// large artist costs tens of minutes per walk while a song lookup is one
	// request. Rows that predate leaf persistence go straight to the song.
	if job.ParentType == "artist" {
		return scheduler.songLeaf(ctx, job)
	}
	key := expansionKey{parentURL: job.ParentURL, codec: job.Codec, language: job.Language}
	var leaves []jobs.Leaf
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		var baselineJobID int64
		leaves, baselineJobID, err = scheduler.resolveExpansion(ctx, key)
		if err != nil {
			return nil, err
		}
		// A row created after the cached walk began may belong to a newly edited
		// playlist. Refresh once rather than applying the older listing to it.
		if job.ID <= baselineJobID {
			break
		}
		scheduler.invalidateExpansion(key)
	}
	if !scheduler.durationsWereWritten(key) {
		durations := map[string]int64{}
		for _, leaf := range leaves {
			if leaf.AdamID != "" && leaf.DurationMS != nil {
				durations[leaf.AdamID] = *leaf.DurationMS
			}
		}
		_, _ = scheduler.store.SetDurations(job.ParentURL, durations)
		scheduler.markDurationsWritten(key)
	}
	// Rows created before leaf persistence still need this expansion, so make
	// it the last one they ever need: write their leaf metadata back now.
	_, _ = scheduler.store.BackfillLeafMetadata(job.ParentURL, leaves)
	for _, leaf := range leaves {
		if leaf.AdamID == adamID(&job) && leaf.Codec == job.Codec {
			scheduler.rememberLeaf(job.ID, leaf)
			return &leaf, nil
		}
	}
	return nil, fmt.Errorf("the parent expansion no longer lists this track in codec %s", job.Codec)
}

// sweepLoop pre-processes queued rows: it resolves the song of each
// metadata-less row once, persists the leaf so the worker never has to look
// it up again, and moves library duplicates straight to skipped without
// spending a download worker on them. Rows checked while no scan exists are
// not marked as checked, so they are re-checked once the scan lands; rows it
// cannot resolve stay queued for the execution-time path, which remains the
// authority.
func (scheduler *Scheduler) sweepLoop(ctx context.Context) {
	gate := make(chan struct{}, scheduler.sweepConcurrency)
	var cursor int64
	state := &sweepState{}
	for {
		if ctx.Err() != nil {
			return
		}
		rows, err := scheduler.store.QueuedAfter(cursor, 100)
		if err != nil {
			scheduler.publishLog(fmt.Sprintf("queue sweep could not read the queue: %v", err))
			if scheduler.sleep(ctx, 30*time.Second) {
				return
			}
			continue
		}
		if len(rows) == 0 {
			if cursor == 0 {
				// Nothing queued at all; there is no reason to poll tightly.
				if scheduler.sleep(ctx, 30*time.Second) {
					return
				}
				continue
			}
			// A pass is done. Rows checked against the current scan generation
			// are skipped in memory, so repeat passes are cheap; nap anyway.
			cursor = 0
			if scheduler.sleep(ctx, 15*time.Second) {
				return
			}
			continue
		}
		cursor = rows[len(rows)-1].ID
		for _, job := range rows {
			select {
			case gate <- struct{}{}:
			case <-ctx.Done():
				return
			}
			go func(job jobs.Job) {
				defer func() { <-gate }()
				scheduler.sweepRow(ctx, job, state)
			}(job)
		}
	}
}

// sweepState is the sweeper's in-memory bookkeeping: lookup failures
// suppressed for thirty minutes, and the scan generation each row was last
// checked against. A restart rebuilding it is harmless -- the cost of a
// re-check is one local match for rows that already carry their leaf.
type sweepState struct {
	failures sync.Map
	checked  sync.Map
}

func (scheduler *Scheduler) sweepRow(ctx context.Context, job jobs.Job, state *sweepState) {
	if job.Force {
		return
	}
	generation := scheduler.sweeper.Generation()
	if generation != nil {
		if checked, ok := state.checked.Load(job.ID); ok && checked == generation {
			return
		}
	}
	var leaf *jobs.Leaf
	if persisted, ok := job.PersistedLeaf(); ok {
		leaf = persisted
	} else {
		// Rows whose lookup failed recently are left to the execution-time
		// path rather than retried in a tight loop.
		if failedAt, failed := state.failures.Load(job.ID); failed && time.Since(failedAt.(time.Time)) < 30*time.Minute {
			return
		}
		resolved, err := scheduler.songLeaf(ctx, job)
		if err != nil {
			state.failures.Store(job.ID, time.Now())
			return
		}
		state.failures.Delete(job.ID)
		leaf = resolved
	}
	reason, duplicate := scheduler.sweeper.Check(ctx, *leaf)
	if generation != nil {
		state.checked.Store(job.ID, generation)
	}
	if !duplicate {
		return
	}
	skipped, err := scheduler.store.SkipIfQueued(job.ID, reason)
	if err != nil || !skipped {
		return
	}
	scheduler.publishJob(job.ID)
}

// songLeaf fetches track metadata straight from the catalogue for a job whose
// artist expansion no longer lists it, and persists it so the lookup is once.
func (scheduler *Scheduler) songLeaf(ctx context.Context, job jobs.Job) (*jobs.Leaf, error) {
	storefront := storefrontOf(job.ParentURL)
	adam := adamID(&job)
	if storefront == "" || adam == "" {
		return nil, fmt.Errorf("cannot build a song URL from parent %q and adam_id %q", job.ParentURL, adam)
	}
	leaves, err := scheduler.expand(ctx, fmt.Sprintf("https://music.apple.com/%s/song/%s", storefront, adam), job.Codec, job.Language)
	if err != nil {
		return nil, err
	}
	for _, leaf := range leaves {
		if leaf.AdamID == adam {
			scheduler.rememberLeaf(job.ID, leaf)
			_, _ = scheduler.store.BackfillLeafMetadata(job.ParentURL, []jobs.Leaf{leaf})
			return &leaf, nil
		}
	}
	return nil, fmt.Errorf("the catalogue no longer lists song %s in storefront %s", adam, storefront)
}

func storefrontOf(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Hostname() != "music.apple.com" {
		return ""
	}
	parts := strings.Split(strings.Trim(parsed.EscapedPath(), "/"), "/")
	if len(parts) == 0 {
		return ""
	}
	return parts[0]
}

// RememberLeaves holds the exact expansion rows that created jobs. It is what
// lets a freshly re-submitted playlist use today's track list even while the
// parent expansion cache still exists for restart recovery of older rows.
func (scheduler *Scheduler) RememberLeaves(leaves []jobs.Leaf, createdIDs []int64) error {
	byKey := map[string]jobs.Leaf{}
	for _, leaf := range leaves {
		byKey[leaf.AdamID+"\x00"+leaf.Codec] = leaf
	}
	for _, jobID := range createdIDs {
		job, err := scheduler.store.Get(jobID)
		if err != nil {
			return err
		}
		leaf, ok := byKey[adamID(job)+"\x00"+job.Codec]
		if !ok {
			continue
		}
		scheduler.rememberLeaf(jobID, leaf)
		if job.DurationMS == nil && leaf.DurationMS != nil {
			if err := scheduler.store.SetDuration(jobID, leaf.DurationMS); err != nil {
				return err
			}
		}
	}
	return nil
}

func (scheduler *Scheduler) rememberedLeaf(jobID int64) (jobs.Leaf, bool) {
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	leaf, ok := scheduler.leaves[jobID]
	return leaf, ok
}

func (scheduler *Scheduler) rememberLeaf(jobID int64, leaf jobs.Leaf) {
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	if _, exists := scheduler.leaves[jobID]; !exists {
		scheduler.leafOrder = append(scheduler.leafOrder, jobID)
	}
	scheduler.leaves[jobID] = leaf
	for len(scheduler.leafOrder) > maxLeafItems {
		oldest := scheduler.leafOrder[0]
		scheduler.leafOrder = scheduler.leafOrder[1:]
		delete(scheduler.leaves, oldest)
	}
}

func (scheduler *Scheduler) forgetLeaf(jobID int64) {
	scheduler.mu.Lock()
	delete(scheduler.leaves, jobID)
	scheduler.mu.Unlock()
}

func (scheduler *Scheduler) durationsWereWritten(key expansionKey) bool {
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	return scheduler.durationsWritten[key]
}

func (scheduler *Scheduler) markDurationsWritten(key expansionKey) {
	scheduler.mu.Lock()
	scheduler.durationsWritten[key] = true
	scheduler.mu.Unlock()
}

func (scheduler *Scheduler) resolveExpansion(ctx context.Context, key expansionKey) ([]jobs.Leaf, int64, error) {
	scheduler.mu.Lock()
	if call, ok := scheduler.expansions[key]; ok {
		scheduler.mu.Unlock()
		select {
		case <-call.done:
			return call.leaves, call.baselineJobID, call.err
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		}
	}
	scheduler.mu.Unlock()
	baselineJobID, err := scheduler.store.MaxJobID()
	if err != nil {
		return nil, 0, err
	}
	scheduler.mu.Lock()
	if call, ok := scheduler.expansions[key]; ok {
		scheduler.mu.Unlock()
		select {
		case <-call.done:
			return call.leaves, call.baselineJobID, call.err
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		}
	}
	call := &expansionCall{done: make(chan struct{}), baselineJobID: baselineJobID}
	scheduler.expansions[key] = call
	scheduler.expansionOrder = append(scheduler.expansionOrder, key)
	for len(scheduler.expansionOrder) > maxExpansionItems {
		oldest := scheduler.expansionOrder[0]
		scheduler.expansionOrder = scheduler.expansionOrder[1:]
		delete(scheduler.expansions, oldest)
	}
	scheduler.mu.Unlock()

	leaves, err := scheduler.expand(ctx, key.parentURL, key.codec, key.language)

	scheduler.mu.Lock()
	if err == nil {
		call.leaves = leaves
	} else if scheduler.expansions[key] == call {
		delete(scheduler.expansions, key)
	}
	call.err = err
	close(call.done)
	scheduler.mu.Unlock()
	return leaves, baselineJobID, err
}

func (scheduler *Scheduler) invalidateExpansion(key expansionKey) {
	scheduler.mu.Lock()
	delete(scheduler.expansions, key)
	scheduler.mu.Unlock()
}

func (scheduler *Scheduler) AnnounceIfIdle(ctx context.Context) error {
	counts, err := scheduler.store.Counts()
	if err != nil {
		return err
	}
	if counts["queued"] != 0 || counts["running"] != 0 || counts["waiting"] != 0 {
		return nil
	}
	if scheduler.hooks.QueueIdle != nil {
		scheduler.hooks.QueueIdle()
	}
	if scheduler.notificationURL == "" {
		return nil
	}
	payload, err := json.Marshal(map[string]any{"event": "queue-idle", "queue": counts})
	if err != nil {
		return err
	}
	for attempt := 0; attempt < 2; attempt++ {
		reqCtx, cancel := context.WithTimeout(ctx, NotificationTimeout)
		request, err := http.NewRequestWithContext(reqCtx, http.MethodPost, scheduler.notificationURL, strings.NewReader(string(payload)))
		if err == nil {
			request.Header.Set("Content-Type", "application/json")
			var response *http.Response
			response, err = http.DefaultClient.Do(request)
			if response != nil {
				if response.StatusCode < 200 || response.StatusCode >= 300 {
					err = fmt.Errorf("notification webhook answered %d", response.StatusCode)
				}
				response.Body.Close()
			}
		}
		cancel()
		if err == nil {
			return nil
		}
	}
	scheduler.publishLog("the idle announcement could not be delivered; the queue is still idle")
	return nil
}
