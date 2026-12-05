package library

import (
	"context"
	"sync"
	"time"
)

const CacheRefreshInterval = 5 * time.Minute

type ScanCache struct {
	roots []string

	scanMu     sync.Mutex
	mu         sync.Mutex
	scan       *LibraryScan
	scannedAt  time.Time
	refreshing bool
}

func NewScanCache(roots []string) *ScanCache {
	return &ScanCache{roots: append([]string(nil), roots...)}
}

func (cache *ScanCache) Current(ctx context.Context) (*LibraryScan, error) {
	cache.mu.Lock()
	scan := cache.scan
	stale := scan == nil || time.Since(cache.scannedAt) >= CacheRefreshInterval
	if scan != nil && stale && !cache.refreshing {
		cache.refreshing = true
		go cache.refresh()
	}
	cache.mu.Unlock()
	if scan != nil {
		return scan, nil
	}
	return cache.refresh()
}

func (cache *ScanCache) Refresh(ctx context.Context) (*LibraryScan, error) {
	return cache.refresh()
}

func (cache *ScanCache) refresh() (*LibraryScan, error) {
	cache.scanMu.Lock()
	defer cache.scanMu.Unlock()
	scan, err := ScanRoots(cache.roots...)
	cache.mu.Lock()
	defer cache.mu.Unlock()
	cache.refreshing = false
	if err == nil {
		cache.scan = scan
		cache.scannedAt = time.Now()
	}
	return scan, err
}

func (cache *ScanCache) Snapshot() *LibraryScan {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	return cache.scan
}
