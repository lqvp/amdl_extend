package library

import (
	"context"
	"sync"
	"time"
)

const CacheRefreshInterval = 5 * time.Minute

type scanCall struct {
	done chan struct{}
	scan *LibraryScan
	err  error
}

type ScanCache struct {
	roots []string

	mu         sync.Mutex
	scan       *LibraryScan
	scannedAt  time.Time
	refreshing bool
	generation uint64
	inflight   map[uint64]*scanCall
}

func NewScanCache(roots []string) *ScanCache {
	return &ScanCache{roots: append([]string(nil), roots...), inflight: map[uint64]*scanCall{}}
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

func (cache *ScanCache) RefreshInBackground() {
	cache.mu.Lock()
	if cache.refreshing {
		cache.mu.Unlock()
		return
	}
	cache.refreshing = true
	cache.mu.Unlock()
	go func() {
		_, _ = cache.refresh(true)
	}()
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
	cache.mu.Lock()
	if !force && cache.scan != nil {
		scan := cache.scan
		cache.mu.Unlock()
		return scan, nil
	}
	generation := cache.generation
	call := cache.inflight[generation]
	owner := false
	if call == nil {
		call = &scanCall{done: make(chan struct{})}
		cache.inflight[generation] = call
		owner = true
	}
	cache.mu.Unlock()

	if !owner {
		<-call.done
		return call.scan, call.err
	}

	scan, err := ScanRoots(cache.roots...)
	cache.mu.Lock()
	if err == nil && generation == cache.generation {
		cache.scan = scan
		cache.scannedAt = time.Now()
	}
	cache.refreshing = false
	delete(cache.inflight, generation)
	call.scan = scan
	call.err = err
	close(call.done)
	cache.mu.Unlock()
	return scan, err
}

func (cache *ScanCache) Snapshot() *LibraryScan {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	return cache.scan
}
