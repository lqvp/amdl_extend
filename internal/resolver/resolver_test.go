package resolver

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
)

const (
	songShareURL = "https://music.apple.com/jp/album/nameless-name-single/1688539265?i=1688539274"
	songURL      = "https://music.apple.com/jp/song/caribbean-blue/339592231"
	albumURL     = "https://music.apple.com/jp/album/nameless-name-single/1688539265"
	playlistURL  = "https://music.apple.com/jp/playlist/bocchi-the-rock/pl.u-Ympg5s39LRqp"
	artistURL    = "https://music.apple.com/jp/artist/x/1688539273"
	videoURL     = "https://music.apple.com/jp/music-video/1800449196"
)

type fakeCatalog struct {
	mu          sync.Mutex
	responses   map[string][]any
	calls       []string
	realURLs    map[string]string
	inFlight    int
	maxInFlight int
}

func (fake *fakeCatalog) Catalog(ctx context.Context, method string, payload any) (json.RawMessage, error) {
	fake.mu.Lock()
	fake.calls = append(fake.calls, method)
	fake.inFlight++
	if fake.inFlight > fake.maxInFlight {
		fake.maxInFlight = fake.inFlight
	}
	values := fake.responses[method]
	fake.mu.Unlock()
	defer func() { fake.mu.Lock(); fake.inFlight--; fake.mu.Unlock() }()
	var value any
	if len(values) > 0 {
		value = values[0]
		fake.mu.Lock()
		fake.responses[method] = values[1:]
		fake.mu.Unlock()
	} else {
		value = map[string]any{"data": []any{}}
	}
	return json.Marshal(value)
}

func (fake *fakeCatalog) RealURL(ctx context.Context, raw string) (string, error) {
	if url, ok := fake.realURLs[raw]; ok {
		return url, nil
	}
	return "", fmt.Errorf("no real url")
}

func track(id, name, trackURL string) map[string]any {
	return map[string]any{"id": id, "type": "songs", "attributes": map[string]any{"name": name, "albumName": "album " + name, "artistName": "artist " + name, "url": trackURL, "durationInMillis": 123456}}
}

func TestParseAppleMusicURLKinds(t *testing.T) {
	cases := []struct{ raw, kind, id string }{
		{songShareURL, "song", "1688539274"},
		{songURL, "song", "339592231"},
		{albumURL, "album", "1688539265"},
		{playlistURL, "playlist", "pl.u-Ympg5s39LRqp"},
		{artistURL, "artist", "1688539273"},
		{videoURL, "music-video", "1800449196"},
	}
	for _, test := range cases {
		parsed := ParseAppleMusicURL(test.raw)
		if parsed == nil || parsed.Type != test.kind || parsed.ID != test.id || parsed.Storefront != "jp" {
			t.Fatalf("%s => %#v", test.raw, parsed)
		}
	}
}

func TestParseRejectsNonCanonicalAndUnsafeHosts(t *testing.T) {
	for _, raw := range []string{
		"http://music.apple.com/jp/album/x/1",
		"https://music.apple.com:8443/jp/album/x/1",
		"https://music.apple.com.attacker.example/jp/album/x/1",
		"https://music.apple.com@evil.example/jp/album/x/1",
		"https://notmusic.apple.com/jp/album/x/1",
	} {
		if ParseAppleMusicURL(raw) != nil {
			t.Fatalf("accepted %s", raw)
		}
	}
}

func TestExpandSongShareUsesSongMetadata(t *testing.T) {
	catalog := &fakeCatalog{responses: map[string][]any{
		"song-info": {map[string]any{"data": []any{map[string]any{"attributes": map[string]any{"name": "song", "albumName": "album", "artistName": "artist", "durationInMillis": 123}}}}},
	}}
	leaves, err := Expand(context.Background(), "  "+songShareURL+"\n", "alac", "ja", catalog)
	if err != nil {
		t.Fatal(err)
	}
	if len(leaves) != 1 || leaves[0].AdamID != "1688539274" || leaves[0].Title != "song" || leaves[0].AlbumName != "album" || leaves[0].DurationMS == nil {
		t.Fatalf("leaves=%#v", leaves)
	}
}

func TestExpandAlbumUsesEmbeddedTracksWhenComplete(t *testing.T) {
	album := map[string]any{"data": []any{map[string]any{
		"id":         "1688539265",
		"attributes": map[string]any{"name": "album", "artistName": "artist", "trackCount": 2},
		"relationships": map[string]any{"tracks": map[string]any{"data": []any{
			track("t1", "first", "https://music.apple.com/jp/album/x/1?i=t1"),
			track("t2", "second", "https://music.apple.com/jp/album/x/1?i=t2"),
		}, "next": "still-present"}},
	}}}
	catalog := &fakeCatalog{responses: map[string][]any{"album-info": {album}}}
	leaves, err := Expand(context.Background(), albumURL, "alac", "ja", catalog)
	if err != nil {
		t.Fatal(err)
	}
	if len(leaves) != 2 || leaves[0].AdamID != "t1" || leaves[1].AdamID != "t2" {
		t.Fatalf("leaves=%#v", leaves)
	}
	for _, call := range catalog.calls {
		if call == "album-tracks" {
			t.Fatalf("paginated despite complete embedded tracks: %v", catalog.calls)
		}
	}
	if leaves[0].AlbumName != "album" || leaves[0].ArtistName != "artist" {
		t.Fatalf("container naming not used: %#v", leaves[0])
	}
}

func TestCollectPagesKeepsRepeatedEntriesAndStopsRepeatedPage(t *testing.T) {
	page1 := []any{track("t1", "one", "u1"), track("t2", "two", "u2")}
	page2 := []any{track("t2", "two", "u2"), track("t3", "three", "u3")}
	offset := 0
	items, err := collectPages(context.Background(), func(requested int) (json.RawMessage, error) {
		if requested != offset {
			t.Fatalf("offset=%d want %d", requested, offset)
		}
		offset += 2
		if requested == 0 {
			return json.Marshal(page1)
		}
		if requested == 2 {
			return json.Marshal(page2)
		}
		return json.Marshal(page2)
	}, 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 4 {
		t.Fatalf("repeated entry was dropped: len=%d", len(items))
	}
}

func TestExpandPlaylistPreservesOrderAndPerTrackNaming(t *testing.T) {
	playlist := map[string]any{"data": []any{map[string]any{
		"id": "pl", "relationships": map[string]any{"tracks": map[string]any{"data": []any{
			track("b", "second-position", "ub"), track("a", "first-position", "ua"),
		}}},
	}}}
	catalog := &fakeCatalog{responses: map[string][]any{"playlist-info-tracks": {playlist}}}
	leaves, err := Expand(context.Background(), playlistURL, "alac", "ja", catalog)
	if err != nil {
		t.Fatal(err)
	}
	if len(leaves) != 2 || leaves[0].AdamID != "b" || leaves[1].AdamID != "a" {
		t.Fatalf("order changed: %#v", leaves)
	}
	if leaves[0].AlbumName != "album second-position" {
		t.Fatalf("track naming missing: %#v", leaves[0])
	}
}

func TestExpandLegacyItunesURLThroughAdapterRedirect(t *testing.T) {
	legacy := "https://itunes.apple.com/jp/album/nameless-name-single/1688539265?i=1688539274"
	catalog := &fakeCatalog{
		realURLs:  map[string]string{legacy: songShareURL},
		responses: map[string][]any{"song-info": {map[string]any{"data": []any{map[string]any{"attributes": map[string]any{"name": "song"}}}}}},
	}
	leaves, err := Expand(context.Background(), legacy, "alac", "ja", catalog)
	if err != nil || len(leaves) != 1 {
		t.Fatalf("leaves=%#v err=%v", leaves, err)
	}
}

func TestNonAppleHostNeverCallsRealURL(t *testing.T) {
	catalog := &fakeCatalog{realURLs: map[string]string{}}
	_, err := Expand(context.Background(), "https://example.com/album/1", "alac", "ja", catalog)
	if err == nil || !strings.Contains(err.Error(), "not an Apple Music URL") {
		t.Fatalf("err=%v", err)
	}
}

func TestMusicVideoNeedsNoCatalogMetadata(t *testing.T) {
	catalog := &fakeCatalog{}
	leaves, err := Expand(context.Background(), videoURL, "alac", "ja", catalog)
	if err != nil {
		t.Fatal(err)
	}
	if len(leaves) != 1 || !leaves[0].IsMusicVideo || len(catalog.calls) != 0 {
		t.Fatalf("leaves=%#v calls=%v", leaves, catalog.calls)
	}
}

func TestArtistExpansionCancellationIsNotPartialSuccess(t *testing.T) {
	catalog := &fakeCatalog{responses: map[string][]any{
		"artist-albums": {[]any{"https://music.apple.com/jp/album/one/1"}},
	}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	leaves, err := Expand(ctx, artistURL, "alac", "ja", catalog)
	if err == nil || leaves != nil {
		t.Fatalf("leaves=%#v err=%v", leaves, err)
	}
}
