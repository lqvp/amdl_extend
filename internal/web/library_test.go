package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/lqvp/amdl_extend/internal/library"
)

func libraryTestServer(t *testing.T) (*Server, string, *http.Cookie) {
	t.Helper()
	server, _, cookie := newJobServer(t)
	root := t.TempDir()
	server.settings.LibraryRoots = []string{root}
	server.settings.RipConcurrency = 4
	for _, directory := range []string{"Artist/Album", "Other/Album"} {
		full := filepath.Join(root, directory)
		if err := os.MkdirAll(full, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(full, "01 Song.m4a"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cache := library.NewScanCache([]string{root})
	server.deps.LibraryCurrent = cache.Current
	server.deps.LibraryRefresh = cache.Refresh
	server.deps.LibrarySnapshot = cache.Snapshot
	server.deps.PoolStatus = func() (int, int) { return 2, 4 }
	server.deps.LaneStatus = func() (int, int) { return 1, 3 }
	return server, root, cookie
}

func TestStatsAPIUsesSnapshotWithoutStartingScan(t *testing.T) {
	server, _, cookie := libraryTestServer(t)
	server.deps.LibrarySnapshot = func() *library.LibraryScan { return nil }
	server.deps.LibraryCurrent = func(ctx context.Context) (*library.LibraryScan, error) {
		t.Fatal("stats triggered a library walk")
		return nil, nil
	}
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, authed(httptest.NewRequest("GET", "/api/stats", nil), cookie))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	libraryBody := body["library"].(map[string]any)
	if libraryBody["scanning"] != true || libraryBody["albums"] != nil {
		t.Fatalf("library=%#v", libraryBody)
	}
	if body["pool"].(map[string]any)["ripping"].(float64) != 2 || body["lanes"].(map[string]any)["total"].(float64) != 3 {
		t.Fatalf("body=%#v", body)
	}
	if body["disk"] == nil || body["per_minute"] == nil || body["throughput"] == nil {
		t.Fatalf("body=%#v", body)
	}
}

func TestLibraryAlbumsArtistsAndScan(t *testing.T) {
	server, _, cookie := libraryTestServer(t)
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, authed(httptest.NewRequest("POST", "/api/library/scan", nil), cookie))
	if recorder.Code != http.StatusOK {
		t.Fatalf("scan=%d body=%s", recorder.Code, recorder.Body.String())
	}
	var scanBody map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &scanBody); err != nil {
		t.Fatal(err)
	}
	if scanBody["albums"].(float64) != 2 || len(scanBody["per_root"].([]any)) != 1 {
		t.Fatalf("scan=%#v", scanBody)
	}

	recorder = httptest.NewRecorder()
	server.ServeHTTP(recorder, authed(httptest.NewRequest("GET", "/api/library/albums?q=other", nil), cookie))
	if recorder.Code != http.StatusOK {
		t.Fatalf("albums=%d body=%s", recorder.Code, recorder.Body.String())
	}
	var listing map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &listing); err != nil {
		t.Fatal(err)
	}
	if listing["total_albums"].(float64) != 2 || len(listing["albums"].([]any)) != 1 {
		t.Fatalf("listing=%#v", listing)
	}
	album := listing["albums"].([]any)[0].(map[string]any)
	if album["name"] != "Album" || album["artist"] != "Other" || album["tracks"].(float64) != 1 {
		t.Fatalf("album=%#v", album)
	}

	recorder = httptest.NewRecorder()
	server.ServeHTTP(recorder, authed(httptest.NewRequest("GET", "/api/library/artists", nil), cookie))
	var artists map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &artists); err != nil {
		t.Fatal(err)
	}
	if len(artists["artists"].([]any)) != 2 {
		t.Fatalf("artists=%#v", artists)
	}
}

func TestLibraryDuplicatesReadOnlyCandidates(t *testing.T) {
	server, _, cookie := libraryTestServer(t)
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, authed(httptest.NewRequest("GET", "/api/library/duplicates", nil), cookie))
	if recorder.Code != http.StatusOK {
		t.Fatalf("duplicates=%d body=%s", recorder.Code, recorder.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["candidate_count"].(float64) != 1 {
		t.Fatalf("body=%#v", body)
	}
	candidate := body["candidates"].([]any)[0].(map[string]any)
	if candidate["directory_count"].(float64) != 2 || candidate["normalized_album"] == "" || candidate["normalized_track"] == "" {
		t.Fatalf("candidate=%#v", candidate)
	}
}
