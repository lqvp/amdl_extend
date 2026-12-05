// Package scheduler owns queue claiming, parking, codec fallback, progress
// coalescing and drain semantics around the vendor adapter client.
package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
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
	LegacyFallbackCodec  = "aac-legacy"
	DefaultDrainTimeout  = 300 * time.Second
	NotificationTimeout  = 5 * time.Second
	maxProgressSeenItems = 1024
)

var codecFailureMarkers = []string{"Audio codec '", "Lossless audio does not exist"}

type Ripper interface {
	StartRip(ctx context.Context, rip vendorclient.RipRequest) (string, error)
	CancelRip(ctx context.Context, ripID string) error
	StreamKind(ctx context.Context, adamID string) (string, error)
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
}

type Options struct {
	Store           *jobs.Store
	Ripper          Ripper
	Expand          ExpandFunc
	Readiness       ReadinessProbe
	Duplicate       DuplicateCheck
	Concurrency     int
	CodecFallback   bool
	DrainTimeout    time.Duration
	NotificationURL string
	Hooks           Hooks
}

type Scheduler struct {
	store           *jobs.Store
	ripper          Ripper
	expand          ExpandFunc
	readiness       ReadinessProbe
	duplicate       DuplicateCheck
	concurrency     int
	codecFallback   bool
	drainTimeout    time.Duration
	notificationURL string
	hooks           Hooks

	mu           sync.Mutex
	paused       bool
	stopping     bool
	runCancel    context.CancelFunc
	inFlight     map[string]int64
	declined     map[int64]string
	progressSeen map[int64]progressSeen
	expansions   map[expansionKey]*expansionCall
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
	done   chan struct{}
	leaves []jobs.Leaf
	err    error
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
	return &Scheduler{
		store: options.Store, ripper: options.Ripper, expand: options.Expand,
		readiness: options.Readiness, duplicate: options.Duplicate,
		concurrency: options.Concurrency, codecFallback: options.CodecFallback,
		drainTimeout: options.DrainTimeout, notificationURL: options.NotificationURL,
		hooks: options.Hooks, inFlight: map[string]int64{}, declined: map[int64]string{}, progressSeen: map[int64]progressSeen{},
		expansions: map[expansionKey]*expansionCall{},
	}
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
	if adamID != "" && scheduler.inFlightJob(adamID) != 0 {
		scheduler.decline(job.ID, adamID)
		return true, scheduler.mark(job.ID, "queued", nil)
	}
	if adamID != "" {
		scheduler.registerInFlight(adamID, job.ID)
	}
	defer func() {
		if adamID != "" {
			scheduler.unregisterInFlight(adamID)
		}
	}()
	err = scheduler.execute(ctx, *job)
	if errors.Is(err, context.Canceled) {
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
		if adamID != "" && scheduler.inFlightJob(adamID) != 0 {
			scheduler.decline(job.ID, adamID)
			_ = scheduler.mark(job.ID, "queued", nil)
			continue
		}
		if scheduler.isDeclined(job.ID) {
			_ = scheduler.mark(job.ID, "queued", nil)
			continue
		}
		if adamID != "" {
			scheduler.registerInFlight(adamID, job.ID)
		}
		err = scheduler.execute(ctx, *job)
		if adamID != "" {
			scheduler.unregisterInFlight(adamID)
		}
		if err != nil {
			if errors.Is(err, context.Canceled) {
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

func (scheduler *Scheduler) inFlightJob(adamID string) int64 {
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	return scheduler.inFlight[adamID]
}

func (scheduler *Scheduler) decline(jobID int64, adamID string) {
	scheduler.mu.Lock()
	scheduler.declined[jobID] = adamID
	scheduler.mu.Unlock()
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

func (scheduler *Scheduler) registerInFlight(adamID string, jobID int64) {
	scheduler.mu.Lock()
	scheduler.inFlight[adamID] = jobID
	scheduler.mu.Unlock()
	scheduler.publishPool()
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
		message := fmt.Sprintf("adam_id=%s could not be expanded from %s any more: %v", adamID(&job), job.ParentURL, err)
		return scheduler.mark(job.ID, "failed", map[string]any{"error": message})
	}
	if !job.Force && !leaf.IsMusicVideo {
		skipReason, duplicate, err := scheduler.duplicate(ctx, *leaf)
		if err != nil {
			return scheduler.mark(job.ID, "failed", map[string]any{"error": err.Error()})
		}
		if duplicate {
			return scheduler.mark(job.ID, "skipped", map[string]any{"skip_reason": skipReason})
		}
	}
	readiness := scheduler.readiness(ctx)
	if readiness.Kind != "serving" {
		return scheduler.park(job, fmt.Errorf("wrapper cannot serve"), readiness)
	}
	request := vendorclient.RipRequest{
		AdamID: leaf.AdamID, Title: leaf.Title, AlbumName: leaf.AlbumName, ArtistName: leaf.ArtistName,
		Codec: leaf.Codec, Language: leaf.Language, URL: leaf.URL, Storefront: leaf.Storefront,
		IsMusicVideo: leaf.IsMusicVideo, DurationMS: leaf.DurationMS, Force: job.Force,
	}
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
	if exists && time.Since(last.at) < ProgressMinInterval && abs(event.Fraction-last.fraction) < ProgressMinFraction {
		scheduler.mu.Unlock()
		return
	}
	scheduler.progressSeen[jobID] = progressSeen{fraction: event.Fraction, at: time.Now()}
	if len(scheduler.progressSeen) > maxProgressSeenItems {
		scheduler.progressSeen = map[int64]progressSeen{jobID: scheduler.progressSeen[jobID]}
	}
	scheduler.mu.Unlock()
	fields := map[string]any{"progress": event.Fraction, "bytes_done": event.BytesDone, "bytes_total": event.BytesTotal}
	if err := scheduler.store.Mark(jobID, "running", fields); err == nil {
		scheduler.publishJob(jobID)
	}
}

func abs(value float64) float64 {
	if value < 0 {
		return -value
	}
	return value
}

func (scheduler *Scheduler) handleFailure(ctx context.Context, job jobs.Job, cause error) error {
	readiness := scheduler.readiness(ctx)
	if readiness.Kind != "serving" {
		return scheduler.park(job, cause, readiness)
	}
	if scheduler.retryWithLegacyCodec(ctx, job, cause) {
		return nil
	}
	return scheduler.mark(job.ID, "failed", map[string]any{"error": fmt.Sprintf("%T: %v", cause, cause)})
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

func (scheduler *Scheduler) retryWithLegacyCodec(ctx context.Context, job jobs.Job, cause error) bool {
	if !scheduler.codecFallback || job.Codec == LegacyFallbackCodec {
		return false
	}
	marker := false
	for _, text := range codecFailureMarkers {
		if strings.Contains(cause.Error(), text) {
			marker = true
			break
		}
	}
	if !marker {
		return false
	}
	kind, err := scheduler.ripper.StreamKind(ctx, adamID(&job))
	if err != nil || kind != "legacy" {
		return false
	}
	if err := scheduler.store.SwitchCodec(job.ID, LegacyFallbackCodec); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "constraint") || strings.Contains(strings.ToLower(err.Error()), "unique") {
			reason := fmt.Sprintf("already queued as %s: this track exists only in the legacy rendition, and another active row for it already asks for that codec", LegacyFallbackCodec)
			_ = scheduler.mark(job.ID, "skipped", map[string]any{"skip_reason": reason})
			return true
		}
		return false
	}
	scheduler.publishLog(fmt.Sprintf("job #%d: %s is not available for this track; retrying once as %s (AAC)", job.ID, job.Codec, LegacyFallbackCodec))
	scheduler.publishJob(job.ID)
	return true
}

func (scheduler *Scheduler) leafFor(ctx context.Context, job jobs.Job) (*jobs.Leaf, error) {
	if scheduler.expand == nil {
		return nil, fmt.Errorf("no parent expansion function is configured")
	}
	key := expansionKey{parentURL: job.ParentURL, codec: job.Codec, language: job.Language}
	leaves, err := scheduler.resolveExpansion(ctx, key)
	if err != nil {
		return nil, err
	}
	durations := map[string]int64{}
	for _, leaf := range leaves {
		if leaf.AdamID != "" && leaf.DurationMS != nil {
			durations[leaf.AdamID] = *leaf.DurationMS
		}
	}
	_, _ = scheduler.store.SetDurations(job.ParentURL, durations)
	for _, leaf := range leaves {
		if leaf.AdamID == adamID(&job) && leaf.Codec == job.Codec {
			return &leaf, nil
		}
	}
	return nil, fmt.Errorf("the parent expansion no longer lists this track in codec %s", job.Codec)
}

func (scheduler *Scheduler) resolveExpansion(ctx context.Context, key expansionKey) ([]jobs.Leaf, error) {
	scheduler.mu.Lock()
	if call, ok := scheduler.expansions[key]; ok {
		scheduler.mu.Unlock()
		select {
		case <-call.done:
			return call.leaves, call.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	call := &expansionCall{done: make(chan struct{})}
	scheduler.expansions[key] = call
	scheduler.mu.Unlock()

	leaves, err := scheduler.expand(ctx, key.parentURL, key.codec, key.language)

	scheduler.mu.Lock()
	if err == nil {
		call.leaves = leaves
	} else {
		delete(scheduler.expansions, key)
	}
	call.err = err
	close(call.done)
	scheduler.mu.Unlock()
	return leaves, err
}

func (scheduler *Scheduler) AnnounceIfIdle(ctx context.Context) error {
	counts, err := scheduler.store.Counts()
	if err != nil {
		return err
	}
	if counts["queued"] != 0 || counts["running"] != 0 || counts["waiting"] != 0 || scheduler.notificationURL == "" {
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
