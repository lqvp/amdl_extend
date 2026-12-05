package library

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func writeFile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestScanRootsAlbumScopesAndDegradedRoots(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "music")
	writeFile(t, filepath.Join(root, "Artist", "Album", "1-01 Song.m4a"))
	writeFile(t, filepath.Join(root, "Artist", "Album", "cover.jpg"))
	writeFile(t, filepath.Join(root, "Artist", "Album", "2-02 Skip.m4a.part"))
	writeFile(t, filepath.Join(root, "Artist", "Loose.m4a"))
	writeFile(t, filepath.Join(root, "Root Loose.m4a"))
	missing := filepath.Join(base, "missing")

	scan, err := ScanRoots(root, missing)
	if err != nil {
		t.Fatal(err)
	}
	if got := scan.Degraded(); !reflect.DeepEqual(got, []string{missing}) {
		t.Fatalf("Degraded() = %#v, want %#v", got, []string{missing})
	}
	if got := scan.PerRoot(); !reflect.DeepEqual(got, []int{3, 0}) {
		t.Fatalf("PerRoot() = %#v, want [3 0]", got)
	}

	byRel := make(map[string]AlbumDir)
	for _, album := range scan.Albums {
		byRel[album.RelPath] = album
	}
	album := byRel["Artist/Album"]
	if album.Name != "Album" || album.Artist == nil || *album.Artist != "Artist" {
		t.Fatalf("unexpected album scope: %#v", album)
	}
	if _, ok := album.TrackKeys["song"]; !ok {
		t.Fatalf("album keys do not contain song: %#v", album.TrackKeys)
	}
	if len(album.TrackKeys) != 1 {
		t.Fatalf(".part or cover files entered track keys: %#v", album.TrackKeys)
	}
	if _, ok := album.TrackDisplay["song"]["1-01 Song"]; !ok {
		t.Fatalf("track display label missing: %#v", album.TrackDisplay)
	}

	loose := byRel["Artist"]
	if loose.Name != "Artist" || loose.Artist != nil {
		t.Fatalf("direct child album scope mismatch: %#v", loose)
	}
	rootAlbum := byRel["."]
	if rootAlbum.Name != "" || rootAlbum.Artist != nil {
		t.Fatalf("root album scope mismatch: %#v", rootAlbum)
	}
	if _, indexed := scan.ByName[AlbumKey(root)]; indexed {
		t.Fatalf("root scope must not enter by_name")
	}
	if len(scan.ByName[AlbumKey("Album")]) != 1 {
		t.Fatalf("album scope missing from by_name: %#v", scan.ByName)
	}
}

func TestScanScopesDoNotMergeChildKeysAndStillDescend(t *testing.T) {
	root := filepath.Join(t.TempDir(), "music")
	writeFile(t, filepath.Join(root, "TEMPLIME", "HIKO.flac"))
	writeFile(t, filepath.Join(root, "TEMPLIME", "Escapism", "01 t.m4a"))

	scan, err := ScanRoots(root)
	if err != nil {
		t.Fatal(err)
	}
	byRel := make(map[string]AlbumDir)
	for _, album := range scan.Albums {
		byRel[album.RelPath] = album
	}
	parent := byRel["TEMPLIME"]
	if _, ok := parent.TrackKeys["hiko"]; !ok || len(parent.TrackKeys) != 1 {
		t.Fatalf("parent keys = %#v", parent.TrackKeys)
	}
	child := byRel["TEMPLIME/Escapism"]
	if _, ok := child.TrackKeys["t"]; !ok || len(child.TrackKeys) != 1 {
		t.Fatalf("child keys = %#v", child.TrackKeys)
	}
}

func TestPunctuationOnlyAlbumAndTitleRemainVisibleButDistinct(t *testing.T) {
	root := filepath.Join(t.TempDir(), "music")
	writeFile(t, filepath.Join(root, "Artist", "!_", "01 t.m4a"))
	writeFile(t, filepath.Join(root, "Artist", "Album Four", "01 ...m4a"))

	scan, err := ScanRoots(root)
	if err != nil {
		t.Fatal(err)
	}
	emptyAlbums := scan.ByName[""]
	if len(emptyAlbums) != 1 || emptyAlbums[0].Name != "!_" {
		t.Fatalf("empty album key group = %#v", emptyAlbums)
	}
	albumFour := scan.ByName["album four"]
	if len(albumFour) != 1 {
		t.Fatalf("album four group = %#v", albumFour)
	}
	if _, ok := albumFour[0].TrackKeys[""]; !ok {
		t.Fatalf("empty title key missing: %#v", albumFour[0].TrackKeys)
	}
	if _, labelled := albumFour[0].TrackDisplay[""]; labelled {
		t.Fatalf("empty key must not have a display label: %#v", albumFour[0].TrackDisplay)
	}
}

func TestSymlinkedDirectoryInsideRootIsNotFollowed(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "music")
	outside := filepath.Join(base, "outside", "Linked Album")
	writeFile(t, filepath.Join(outside, "01 t.m4a"))
	writeFile(t, filepath.Join(root, "Artist", "Album", "01 s.m4a"))
	if err := os.Symlink(filepath.Join(base, "outside"), filepath.Join(root, "Linked")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	scan, err := ScanRoots(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, album := range scan.Albums {
		if strings.Contains(album.RelPath, "Linked") {
			t.Fatalf("symlinked directory was walked: %#v", scan.Albums)
		}
	}
	if len(scan.ByName["album"]) != 1 {
		t.Fatalf("real album missing after symlink: %#v", scan.Albums)
	}
}

func TestEmptyAndFileRootsAreValidOrDegraded(t *testing.T) {
	scan, err := ScanRoots()
	if err != nil {
		t.Fatal(err)
	}
	if len(scan.Roots) != 0 || len(scan.Reachable) != 0 || len(scan.Albums) != 0 || len(scan.ByName) != 0 {
		t.Fatalf("empty scan = %#v", scan)
	}

	file := filepath.Join(t.TempDir(), "not-a-dir")
	writeFile(t, file)
	scan, err = ScanRoots(file)
	if err != nil {
		t.Fatal(err)
	}
	if len(scan.Reachable) != 1 || scan.Reachable[0] || len(scan.Degraded()) != 1 {
		t.Fatalf("file root scan = %#v", scan)
	}
}

func TestPurePosixPathMatchesPathlibLexicalCleanup(t *testing.T) {
	tests := map[string]string{
		"":        ".",
		".":       ".",
		"./":      ".",
		"./a":     "a",
		"../":     "..",
		"../a":    "../a",
		"a/":      "a",
		"a//b":    "a/b",
		"a/./b":   "a/b",
		"a/../b":  "a/../b",
		"/":       "/",
		"//":      "//",
		"///":     "/",
		"/a/":     "/a",
		"/a//b":   "/a/b",
		"//a//b":  "//a/b",
		"///a//b": "/a/b",
		"/a/./b":  "/a/b",
		"/a/../b": "/a/../b",
		"//./a":   "//a",
		"//../a":  "//../a",
	}
	for input, want := range tests {
		if got := purePosixPath(input); got != want {
			t.Errorf("purePosixPath(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestScanRootsKeepsRootSpellingForSymlinkedRoot(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "target")
	writeFile(t, filepath.Join(target, "Artist", "Album", "01 Song.m4a"))
	link := filepath.Join(base, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	scan, err := ScanRoots(link + "/")
	if err != nil {
		t.Fatal(err)
	}
	if scan.Roots[0] != link {
		t.Fatalf("root spelling changed: %q, want %q", scan.Roots[0], link)
	}
	if len(scan.Albums) != 1 || scan.Albums[0].RelPath != "Artist/Album" {
		t.Fatalf("unexpected albums: %#v", scan.Albums)
	}
}

func TestScanCacheInitialScanIsSharedByConcurrentWaiters(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "Artist", "Album"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "Artist", "Album", "01 Song.m4a"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	cache := NewScanCache([]string{root})
	const waiters = 8
	results := make(chan *LibraryScan, waiters)
	errors := make(chan error, waiters)
	start := make(chan struct{})
	for range waiters {
		go func() {
			<-start
			scan, err := cache.Current(context.Background())
			results <- scan
			errors <- err
		}()
	}
	close(start)
	first := <-results
	if err := <-errors; err != nil {
		t.Fatal(err)
	}
	for range waiters - 1 {
		scan := <-results
		if err := <-errors; err != nil {
			t.Fatal(err)
		}
		if scan != first {
			t.Fatal("concurrent initial scans did not share the first result")
		}
	}
}

func TestScanCacheInvalidateDiscardsAnInFlightResult(t *testing.T) {
	root := t.TempDir()
	cache := NewScanCache([]string{root})
	first, err := cache.Current(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if first == nil {
		t.Fatal("expected an initial scan")
	}
	cache.Invalidate()
	if snapshot := cache.Snapshot(); snapshot != nil {
		t.Fatal("invalidate left a stale snapshot visible")
	}
	second, err := cache.Current(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if second == first {
		t.Fatal("invalidate did not force a fresh scan")
	}
}
