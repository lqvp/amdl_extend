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
	generation uint64
}

func NewScanCache(roots []string) *ScanCache {
	return &ScanCache{roots: append([]string(nil), roots...)}
}

func (cache *ScanCache) Current(ctx context.Context) (*LibraryScan, error) {
	cache.mu.Lock()
	scan := cache.scan
	stale := scan != nil && time.Since(cache.scannedAt) >= CacheRefreshInterval
	if stale && !cache.refreshing {
		cache.refreshing = true
		go func() {
			_, _ = cache.refresh(true)
		}()
	}
	cache.mu.Unlock()
	if scan != nil {
		return scan, nil
	}
	return cache.refresh(false)
}

func (cache *ScanCache) Refresh(ctx context.Context) (*LibraryScan, error) {
	return cache.refresh(true)
}

func (cache *ScanCache) Invalidate() {
	cache.mu.Lock()
	cache.scan = nil
	cache.scannedAt = time.Time{}
	cache.generation++
	cache.mu.Unlock()
}

func (cache *ScanCache) refresh(force bool) (*LibraryScan, error) {
	cache.scanMu.Lock()
	defer cache.scanMu.Unlock()

	cache.mu.Lock()
	if !force && cache.scan != nil {
		scan := cache.scan
		cache.mu.Unlock()
		return scan, nil
	}
	generation := cache.generation
	cache.mu.Unlock()

	scan, err := ScanRoots(cache.roots...)
	cache.mu.Lock()
	defer cache.mu.Unlock()
	cache.refreshing = false
	if err == nil && generation == cache.generation {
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
