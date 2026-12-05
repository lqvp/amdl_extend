package library

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRefreshInBackgroundStartsInitialScan(t *testing.T) {
	root := t.TempDir()
	album := filepath.Join(root, "Artist", "Album")
	if err := os.MkdirAll(album, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(album, "01 Song.m4a"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	cache := NewScanCache([]string{root})
	cache.RefreshInBackground()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cache.Snapshot() != nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("background scan did not populate the snapshot")
}
