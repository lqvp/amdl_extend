package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/lqvp/amdl_extend/internal/adapter"
	"github.com/lqvp/amdl_extend/internal/auth"
	"github.com/lqvp/amdl_extend/internal/config"
	"github.com/lqvp/amdl_extend/internal/events"
	"github.com/lqvp/amdl_extend/internal/jobs"
	"github.com/lqvp/amdl_extend/internal/library"
	"github.com/lqvp/amdl_extend/internal/resolver"
	"github.com/lqvp/amdl_extend/internal/scheduler"
	"github.com/lqvp/amdl_extend/internal/vendorclient"
	"github.com/lqvp/amdl_extend/internal/web"
	"github.com/lqvp/amdl_extend/internal/wrappers"
)

func main() {
	os.Exit(run())
}

func run() int {
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	settings, err := config.Load()
	if err != nil {
		logger.Error("configuration error", "error", err)
		return 1
	}
	if err := config.ValidateStaticDownloadRoot(settings.AdapterTSRoot, settings.LibraryRoots); err != nil {
		logger.Error("amcore-ts download path error", "error", err)
		return 1
	}

	store, err := jobs.Open(settings.DBPath)
	if err != nil {
		logger.Error("job store error", "error", err)
		return 1
	}
	defer store.Close()

	sessions, err := auth.NewStore(settings.SessionSecret)
	if err != nil {
		logger.Error("session configuration error", "error", err)
		return 1
	}

	broker := events.NewBroker(events.SubscriberQueueSize)
	recentLog := events.NewRecentLog(events.RecentLogLines)
	publishLog := func(line string) {
		seq := recentLog.Append(line)
		_ = broker.Publish("jobs", map[string]any{"kind": "log", "line": line, "seq": seq})
	}

	wrapperBinary := wrapperBinaryFor(settings)
	laneSpecs, err := wrappers.LaneSpecs(wrappers.LaneSettings{
		WrapperLanes:   settings.WrapperLanes,
		WrapperBaseDir: settings.WrapperBaseDir, WrapperPort: settings.WrapperPort,
	})
	if err != nil {
		logger.Error("wrapper lane configuration error", "error", err)
		return 1
	}
	routerPort := 0
	if len(laneSpecs) > 1 {
		routerPort = settings.WrapperPort
	}
	wrapperPool := wrappers.NewPool(laneSpecs, wrapperBinary, settings.WrapperHost, publishLog, routerPort, nil)
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = wrapperPool.Stop(ctx)
	}()
	wrapperState := web.NewWrapperRuntimeState()
	if err := wrapperPool.Start(context.Background()); err != nil {
		wrapperState.SetStartupError(err.Error())
		// A fresh install has no Apple account, and the queue page is how that gets fixed.
		// Record the start failure and keep serving rather than making the whole
		// hub unreachable before login can happen.
		publishLog(fmt.Sprintf("the wrapper did not start: %v", err))
	}

	var routerServer *http.Server
	if len(laneSpecs) > 1 {
		ports := make([]int, 0, len(laneSpecs))
		for _, spec := range laneSpecs {
			ports = append(ports, spec.Port)
		}
		laneRouter := wrappers.NewLaneRouter(ports, settings.WrapperHost, 30*time.Second)
		routerServer = &http.Server{
			Addr: net.JoinHostPort(settings.WrapperHost, strconv.Itoa(settings.WrapperPort)),
			Handler: wrappers.RouterHandler(laneRouter, func(ctx context.Context) (wrappers.ReadinessView, error) {
				return wrapperPool.ReadyView(ctx, laneSpecs), nil
			}),
			ReadHeaderTimeout: 5 * time.Second,
		}
		defer func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = routerServer.Shutdown(ctx)
		}()
		routerListener, err := net.Listen("tcp", routerServer.Addr)
		if err != nil {
			logger.Error("wrapper lane router did not start", "error", err)
			return 1
		}
		go func() {
			if err := routerServer.Serve(routerListener); err != nil && !errors.Is(err, http.ErrServerClosed) {
				publishLog(fmt.Sprintf("wrapper lane router stopped: %v", err))
			}
		}()
	}

	adapterCommand := adapterCommandFor(settings)
	vendorAdapter, err := adapter.New(adapter.Options{
		Command:     adapterCommand,
		SocketPath:  settings.AdapterSocket,
		StartupWait: 20 * time.Second,
		StopWait:    10 * time.Second,
		LogSink:     func(line string) { logger.Info("vendor adapter", "line", line); publishLog(line) },
		ExtraEnv:    []string{"AMD_TS_LANGUAGE=" + settings.AdapterTSLanguage},
	})
	if err != nil {
		logger.Error("vendor adapter configuration error", "error", err)
		return 1
	}
	if err := vendorAdapter.Start(context.Background()); err != nil {
		logger.Error("vendor adapter did not start", "error", err)
		return 1
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cancel()
		if err := vendorAdapter.Stop(ctx); err != nil {
			logger.Error("vendor adapter shutdown error", "error", err)
		}
	}()

	adapterClient := vendorAdapter.Client()
	var languageMu sync.Mutex
	cachedLanguage := ""
	defaultLanguage := func() string {
		languageMu.Lock()
		defer languageMu.Unlock()
		if cachedLanguage != "" {
			return cachedLanguage
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		health, err := adapterClient.Health(ctx)
		cancel()
		if err != nil {
			return ""
		}
		if language, ok := health["region_language"].(string); ok {
			cachedLanguage = language
		}
		return cachedLanguage
	}

	uiScanCache := library.NewScanCache(settings.LibraryRoots)
	schedulerScanCache := library.NewScanCache(settings.LibraryRoots)
	duplicateCheck := func(ctx context.Context, leaf jobs.Leaf) (string, bool, error) {
		return checkDuplicate(ctx, schedulerScanCache, adapterClient, leaf, settings.DedupArtistScope)
	}
	readinessProbe := func(ctx context.Context) wrappers.Readiness {
		states := wrapperPool.LaneReadiness(ctx)
		result := wrappers.Readiness{Kind: "down", Detail: "no wrapper lane is running"}
		for _, state := range states {
			if state.Kind == "serving" {
				return state
			}
			if state.Kind == "fatal" {
				result = state
			} else if result.Kind != "fatal" && state.Kind == "no-account" {
				result = state
			} else if result.Kind != "fatal" && result.Kind != "no-account" {
				result = state
			}
		}
		return result
	}
	publishJob := func(jobID int64) {
		job, err := store.Get(jobID)
		if err == nil && job != nil {
			_ = broker.Publish("jobs", map[string]any{"kind": "job", "job": web.JobPayload(*job)})
		}
	}

	jobScheduler := scheduler.New(scheduler.Options{
		Store: store, Ripper: adapterClient,
		Expand: func(ctx context.Context, parentURL, codec, language string) ([]jobs.Leaf, error) {
			return resolver.Expand(ctx, parentURL, codec, language, adapterClient)
		},
		Readiness: readinessProbe, Duplicate: duplicateCheck,
		Sweeper:         &scanSweepChecker{cache: schedulerScanCache, client: adapterClient, scope: settings.DedupArtistScope},
		Concurrency:     settings.RipConcurrency,
		NotificationURL: settings.NotifyWebhookURL,
		Hooks: scheduler.Hooks{
			PublishJob: publishJob,
			PublishLog: publishLog,
			PublishPool: func(running, limit int) {
				_ = broker.Publish("jobs", map[string]any{"kind": "pool", "ripping": running, "limit": limit})
			},
			PublishWrapperProblem: func(problem string) {
				if problem != "" {
					publishLog("wrapper problem: " + problem)
				}
			},
			QueueIdle: schedulerScanCache.Invalidate,
		},
	})
	if recovered, err := store.RecoverInterrupted(); err == nil && recovered > 0 {
		publishLog(fmt.Sprintf("recovered %d interrupted job(s) as waiting", recovered))
	}
	if counts, err := store.Counts(); err == nil && counts["queued"]+counts["waiting"]+counts["running"] == 0 {
		uiScanCache.RefreshInBackground()
	}
	runtimeCtx, stopRuntime := context.WithCancel(context.Background())
	schedulerDone := make(chan error, 1)
	go func() { schedulerDone <- jobScheduler.Run(runtimeCtx) }()
	defer func() {
		_ = jobScheduler.StopAndDrain(context.Background())
		stopRuntime()
		select {
		case err := <-schedulerDone:
			if err != nil {
				logger.Error("scheduler stopped with an error", "error", err)
			}
		case <-time.After(3 * time.Second):
			logger.Error("scheduler did not stop cleanly")
		}
	}()

	server := &http.Server{
		Addr: net.JoinHostPort(settings.Bind, strconv.Itoa(settings.Port)),
		Handler: web.New(settings, sessions, store, web.Dependencies{
			Catalog: adapterClient, DefaultLanguage: defaultLanguage,
			PrescanDuplicate: func(ctx context.Context, leaf jobs.Leaf) (string, bool) {
				return prescanDuplicate(ctx, schedulerScanCache, adapterClient, leaf, settings.DedupArtistScope)
			},
			RememberLeaves: jobScheduler.RememberLeaves, SetPaused: jobScheduler.SetPaused, PublishJob: publishJob,
			Events: broker, RecentLog: recentLog,
			LibraryCurrent: uiScanCache.Current, LibraryRefresh: uiScanCache.Refresh, LibrarySnapshot: uiScanCache.Snapshot,
			PoolStatus:  jobScheduler.PoolStatus,
			WrapperPool: wrapperPool, WrapperState: wrapperState, ResumeWaiting: func() int {
				count, err := store.ResumeWaiting()
				if err != nil {
					return 0
				}
				return int(count)
			},
			LaneStatus: func() (int, int) {
				running := 0
				for _, lane := range wrapperPool.Lanes() {
					if lane.Running() {
						running++
					}
				}
				return running, len(wrapperPool.Lanes())
			},
			PublishBatch: func(url string, created, deduplicated []int64) {
				_ = broker.Publish("jobs", map[string]any{"kind": "batch", "url": url, "created": created, "deduplicated": deduplicated})
			},
		}),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errorsCh := make(chan error, 1)
	go func() {
		logger.Info("amd-hub listening", "addr", server.Addr)
		errorsCh <- server.ListenAndServe()
	}()

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	select {
	case sig := <-signals:
		logger.Info("shutting down", "signal", sig.String())
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := server.Shutdown(ctx); err != nil {
			logger.Error("shutdown error", "error", err)
			return 1
		}
	case err := <-errorsCh:
		if !errors.Is(err, http.ErrServerClosed) {
			logger.Error("server error", "error", err)
			return 1
		}
	}
	return 0
}

func wrapperBinaryFor(settings *config.Settings) string {
	return settings.AdapterTSWrapper
}

func adapterCommandFor(settings *config.Settings) []string {
	return []string{settings.AdapterNode, settings.AdapterTSEntry}
}

func checkDuplicate(ctx context.Context, scanCache *library.ScanCache, client *vendorclient.Client, leaf jobs.Leaf, artistScope string) (string, bool, error) {
	scan, err := scanCache.Current(ctx)
	if err != nil {
		return "", false, err
	}
	return matchDuplicate(ctx, scan, client, leaf, artistScope)
}

func matchDuplicate(ctx context.Context, scan *library.LibraryScan, client *vendorclient.Client, leaf jobs.Leaf, artistScope string) (string, bool, error) {
	rendered, err := client.RenderSongFilename(ctx, vendorclient.RipRequestForLeaf(leaf, false), 1)
	if err != nil {
		return "", false, fmt.Errorf("vendor adapter could not render the output filename: %w", err)
	}
	hit, err := library.FindDuplicate(scan, leaf.AlbumName, rendered, leaf.ArtistName, artistScope)
	if err != nil || hit == nil {
		return "", false, err
	}
	return "duplicate:" + strings.Join(hit.Resolved, "|"), true, nil
}

// scanSweepChecker is the queue sweeper's SweepChecker backed by the scan
// cache. The generation token is the scan pointer itself: a refresh installs
// a new scan object, which is exactly when a row's earlier miss can have
// become a duplicate.
type scanSweepChecker struct {
	cache  *library.ScanCache
	client *vendorclient.Client
	scope  string
}

func (checker *scanSweepChecker) Generation() any {
	scan := checker.cache.Snapshot()
	if scan == nil {
		return nil
	}
	return scan
}

func (checker *scanSweepChecker) Check(ctx context.Context, leaf jobs.Leaf) (string, bool) {
	scan := checker.cache.Snapshot()
	if scan == nil {
		return "", false
	}
	reason, duplicate, err := matchDuplicate(ctx, scan, checker.client, leaf, checker.scope)
	if err != nil {
		return "", false
	}
	return reason, duplicate
}

// prescanDuplicate is the enqueue-time duplicate check. It reads the scan
// snapshot rather than Current so a cold cache never puts the 153 s library
// walk on the enqueue path; rows the snapshot cannot judge are created
// queued and the execution-time check stays the authority for them. Errors
// answer "not a duplicate" for the same reason.
func prescanDuplicate(ctx context.Context, scanCache *library.ScanCache, client *vendorclient.Client, leaf jobs.Leaf, artistScope string) (string, bool) {
	scan := scanCache.Snapshot()
	if scan == nil {
		return "", false
	}
	reason, duplicate, err := matchDuplicate(ctx, scan, client, leaf, artistScope)
	if err != nil {
		return "", false
	}
	return reason, duplicate
}
