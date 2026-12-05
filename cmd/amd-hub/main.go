package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/lqvp/amdl_extend/internal/adapter"
	"github.com/lqvp/amdl_extend/internal/auth"
	"github.com/lqvp/amdl_extend/internal/config"
	"github.com/lqvp/amdl_extend/internal/jobs"
	"github.com/lqvp/amdl_extend/internal/web"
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

	vendorAdapter, err := adapter.New(adapter.Options{
		Command:     []string{settings.AdapterPython, "-m", "vendor_adapter.app"},
		SocketPath:  settings.AdapterSocket,
		StartupWait: 20 * time.Second,
		StopWait:    10 * time.Second,
		LogSink:     func(line string) { logger.Info("vendor adapter", "line", line) },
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

	server := &http.Server{
		Addr:              net.JoinHostPort(settings.Bind, strconv.Itoa(settings.Port)),
		Handler:           web.New(settings, sessions, store, web.Dependencies{Catalog: adapterClient, DefaultLanguage: defaultLanguage}),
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
