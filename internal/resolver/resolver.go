// Package resolver expands Apple Music URLs into individual leaves through the
// vendor adapter's catalogue API. Pagination and ordering semantics mirror the
// Python hub because the queue depends on them.
package resolver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"sync"

	"github.com/lqvp/amdl_extend/internal/jobs"
)

const (
	AlbumTrackPageSize     = 300
	PlaylistTrackPageSize  = 100
	MaxContainerPages      = 1000
	ArtistAlbumConcurrency = 8
)

var appleHostSuffixes = []string{"music.apple.com", "itunes.apple.com"}

type ResolveError struct{ Message string }

func (err ResolveError) Error() string { return err.Message }

type ParsedURL struct {
	URL        string
	Storefront string
	Type       string
	ID         string
}

type Catalog interface {
	Catalog(ctx context.Context, method string, payload any) (json.RawMessage, error)
	RealURL(ctx context.Context, url string) (string, error)
}

func ParseAppleMusicURL(raw string) *ParsedURL {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.Port() != "" || strings.ToLower(parsed.Hostname()) != "music.apple.com" {
		return nil
	}
	parts := strings.Split(strings.Trim(parsed.EscapedPath(), "/"), "/")
	if len(parts) < 3 {
		return nil
	}
	storefront := parts[0]
	kind := parts[1]
	id := parts[len(parts)-1]
	if id == "" {
		return nil
	}
	if kind == "album" {
		if trackID := parsed.Query().Get("i"); trackID != "" {
			return &ParsedURL{URL: raw, Storefront: storefront, Type: "song", ID: trackID}
		}
	}
	switch kind {
	case "song", "album", "playlist", "artist", "music-video":
		return &ParsedURL{URL: raw, Storefront: storefront, Type: kind, ID: id}
	default:
		return nil
	}
}

func IsAppleHost(raw string) bool {
	parsed, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	for _, suffix := range appleHostSuffixes {
		if host == suffix || strings.HasSuffix(host, "."+suffix) {
			return true
		}
	}
	return false
}

func asMap(value any) map[string]any {
	if object, ok := value.(map[string]any); ok {
		return object
	}
	return nil
}

func asList(value any) []any {
	if list, ok := value.([]any); ok {
		return list
	}
	return nil
}

func text(value any) string {
	if value, ok := value.(string); ok {
		return value
	}
	return ""
}

func durationMS(value any) *int64 {
	number, ok := value.(float64)
	if !ok || number <= 0 {
		return nil
	}
	result := int64(number)
	return &result
}

func required(value any, what, rawURL, subject string) (string, error) {
	result := text(value)
	if strings.TrimSpace(result) == "" {
		if subject == "" {
			subject = rawURL
		}
		return "", ResolveError{fmt.Sprintf("%s resolved to a %s with no id, so there is nothing to fetch; the whole expansion is refused instead of returning a short list that looks complete", subject, what)}
	}
	return result, nil
}

func decode(raw json.RawMessage) (any, error) {
	var value any
	if len(raw) == 0 {
		return nil, nil
	}
	err := json.Unmarshal(raw, &value)
	return value, err
}

func first(payload any, kind, rawURL string) (map[string]any, error) {
	data := asList(asMap(payload)["data"])
	if len(data) == 0 {
		return nil, ResolveError{fmt.Sprintf("the catalogue returned no %s for %s; empty data means the id does not name a %s in that storefront", kind, rawURL, kind)}
	}
	return asMap(data[0]), nil
}

func itemID(item any) string {
	object := asMap(item)
	if object == nil {
		return ""
	}
	return text(object["id"])
}

func collectPages(ctx context.Context, fetch func(offset int) (json.RawMessage, error), pageSize int, expected *int) ([]any, error) {
	collected := []any{}
	seen := map[string]bool{}
	servedPages := map[string]bool{}
	for pageNumber := 0; pageNumber < MaxContainerPages; pageNumber++ {
		offset := pageNumber * pageSize
		raw, err := fetch(offset)
		if err != nil {
			return nil, err
		}
		decoded, err := decode(raw)
		if err != nil {
			return nil, err
		}
		page := asList(decoded)
		if len(page) == 0 {
			return collected, nil
		}
		ids := make([]string, len(page))
		for index, item := range page {
			ids[index] = itemID(item)
		}
		key := strings.Join(ids, "\x00")
		if servedPages[key] {
			return collected, nil
		}
		servedPages[key] = true
		for _, id := range ids {
			if id != "" {
				seen[id] = true
			}
		}
		collected = append(collected, page...)
		if expected != nil && len(seen) >= *expected {
			return collected, nil
		}
		if len(page) < pageSize {
			return collected, nil
		}
	}
	return collected, nil
}

func trackLeaf(track any, codec, language, storefront, containerURL, albumName, artistName string) (jobs.Leaf, error) {
	object := asMap(track)
	if object == nil {
		return jobs.Leaf{}, ResolveError{"a catalogue track was not an object"}
	}
	attributes := asMap(object["attributes"])
	title := text(attributes["name"])
	adamID, err := required(object["id"], "track", containerURL, title)
	if err != nil {
		return jobs.Leaf{}, err
	}
	if albumName == "" {
		albumName = text(attributes["albumName"])
	}
	if artistName == "" {
		artistName = text(attributes["artistName"])
	}
	trackURL := text(attributes["url"])
	if trackURL == "" {
		trackURL = containerURL
	}
	return jobs.Leaf{
		AdamID: adamID, Title: title, AlbumName: albumName, ArtistName: artistName,
		Codec: codec, Language: language, URL: trackURL, Storefront: storefront,
		IsMusicVideo: text(object["type"]) == "music-videos", DurationMS: durationMS(attributes["durationInMillis"]),
	}, nil
}

func albumLeaves(ctx context.Context, parsed *ParsedURL, codec, language string, catalog Catalog) ([]jobs.Leaf, error) {
	raw, err := catalog.Catalog(ctx, "album-info", map[string]any{"album_id": parsed.ID, "storefront": parsed.Storefront, "lang": language})
	if err != nil {
		return nil, err
	}
	decoded, err := decode(raw)
	if err != nil {
		return nil, err
	}
	album, err := first(decoded, "album", parsed.URL)
	if err != nil {
		return nil, err
	}
	attributes := asMap(album["attributes"])
	albumName := text(attributes["name"])
	artistName := text(attributes["artistName"])
	relationships := asMap(album["relationships"])
	tracksRelationship := asMap(relationships["tracks"])
	embedded := asList(tracksRelationship["data"])
	var expected *int
	if count, ok := attributes["trackCount"].(float64); ok {
		value := int(count)
		expected = &value
	}
	incomplete := false
	if expected != nil {
		incomplete = len(embedded) < *expected
	} else {
		incomplete = text(tracksRelationship["next"]) != ""
	}
	tracks := embedded
	if incomplete {
		tracks, err = collectPages(ctx, func(offset int) (json.RawMessage, error) {
			return catalog.Catalog(ctx, "album-tracks", map[string]any{"album_id": parsed.ID, "storefront": parsed.Storefront, "lang": language, "offset": offset})
		}, AlbumTrackPageSize, expected)
		if err != nil {
			return nil, err
		}
	}
	leaves := make([]jobs.Leaf, 0, len(tracks))
	for _, track := range tracks {
		leaf, err := trackLeaf(track, codec, language, parsed.Storefront, parsed.URL, albumName, artistName)
		if err != nil {
			return nil, err
		}
		leaves = append(leaves, leaf)
	}
	return leaves, nil
}

func playlistLeaves(ctx context.Context, parsed *ParsedURL, codec, language string, catalog Catalog) ([]jobs.Leaf, error) {
	raw, err := catalog.Catalog(ctx, "playlist-info-tracks", map[string]any{"playlist_id": parsed.ID, "storefront": parsed.Storefront, "lang": language})
	if err != nil {
		return nil, err
	}
	decoded, err := decode(raw)
	if err != nil {
		return nil, err
	}
	playlist, err := first(decoded, "playlist", parsed.URL)
	if err != nil {
		return nil, err
	}
	relationships := asMap(playlist["relationships"])
	tracksRelationship := asMap(relationships["tracks"])
	tracks := asList(tracksRelationship["data"])
	if text(tracksRelationship["next"]) != "" {
		tracks, err = collectPages(ctx, func(offset int) (json.RawMessage, error) {
			return catalog.Catalog(ctx, "playlist-tracks", map[string]any{"playlist_id": parsed.ID, "storefront": parsed.Storefront, "lang": language, "offset": offset})
		}, PlaylistTrackPageSize, nil)
		if err != nil {
			return nil, err
		}
	}
	leaves := make([]jobs.Leaf, 0, len(tracks))
	for _, track := range tracks {
		leaf, err := trackLeaf(track, codec, language, parsed.Storefront, parsed.URL, "", "")
		if err != nil {
			return nil, err
		}
		leaves = append(leaves, leaf)
	}
	return leaves, nil
}

func songLeaves(ctx context.Context, parsed *ParsedURL, codec, language string, catalog Catalog) ([]jobs.Leaf, error) {
	raw, err := catalog.Catalog(ctx, "song-info", map[string]any{"song_id": parsed.ID, "storefront": parsed.Storefront, "lang": language})
	if err != nil {
		return nil, err
	}
	decoded, err := decode(raw)
	if err != nil {
		return nil, err
	}
	data := asList(asMap(decoded)["data"])
	if len(data) == 0 {
		return nil, ResolveError{fmt.Sprintf("the catalogue has no song %s in storefront %s", parsed.ID, parsed.Storefront)}
	}
	attributes := asMap(asMap(data[0])["attributes"])
	adamID, err := required(parsed.ID, "song", parsed.URL, "")
	if err != nil {
		return nil, err
	}
	return []jobs.Leaf{{
		AdamID: adamID, Title: text(attributes["name"]), AlbumName: text(attributes["albumName"]),
		ArtistName: text(attributes["artistName"]), Codec: codec, Language: language,
		URL: parsed.URL, Storefront: parsed.Storefront, DurationMS: durationMS(attributes["durationInMillis"]),
	}}, nil
}

func videoLeaf(parsed *ParsedURL, codec, language string) (jobs.Leaf, error) {
	adamID, err := required(parsed.ID, "music video", parsed.URL, "")
	if err != nil {
		return jobs.Leaf{}, err
	}
	return jobs.Leaf{AdamID: adamID, Codec: codec, Language: language, URL: parsed.URL, Storefront: parsed.Storefront, IsMusicVideo: true}, nil
}

func expandParsed(ctx context.Context, parsed *ParsedURL, codec, language string, catalog Catalog) ([]jobs.Leaf, error) {
	switch parsed.Type {
	case "album":
		return albumLeaves(ctx, parsed, codec, language, catalog)
	case "song":
		return songLeaves(ctx, parsed, codec, language, catalog)
	case "playlist":
		return playlistLeaves(ctx, parsed, codec, language, catalog)
	case "artist":
		return artistLeaves(ctx, parsed, codec, language, catalog)
	case "music-video":
		leaf, err := videoLeaf(parsed, codec, language)
		return []jobs.Leaf{leaf}, err
	default:
		return nil, ResolveError{fmt.Sprintf("%s parsed as %q, which is not a supported Apple Music URL kind", parsed.URL, parsed.Type)}
	}
}

func artistLeaves(ctx context.Context, parsed *ParsedURL, codec, language string, catalog Catalog) ([]jobs.Leaf, error) {
	raw, err := catalog.Catalog(ctx, "artist-albums", map[string]any{"artist_id": parsed.ID, "storefront": parsed.Storefront, "lang": language})
	if err != nil {
		return nil, err
	}
	decoded, err := decode(raw)
	if err != nil {
		return nil, err
	}
	albumURLs := []string{}
	for _, value := range asList(decoded) {
		albumURLs = append(albumURLs, text(value))
	}
	albums := make([]*ParsedURL, 0, len(albumURLs))
	for _, rawURL := range albumURLs {
		album := ParseAppleMusicURL(rawURL)
		if album == nil {
			return nil, ResolveError{fmt.Sprintf("the artist %s lists %q, which is not an Apple Music URL; refusing the whole expansion", parsed.ID, rawURL)}
		}
		albums = append(albums, album)
	}
	results := make([][]jobs.Leaf, len(albums))
	errs := make([]error, len(albums))
	gate := make(chan struct{}, ArtistAlbumConcurrency)
	var wg sync.WaitGroup
	parentCtx := ctx
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	for index, album := range albums {
		wg.Add(1)
		go func(index int, album *ParsedURL) {
			defer wg.Done()
			select {
			case gate <- struct{}{}:
				defer func() { <-gate }()
			case <-ctx.Done():
				errs[index] = ctx.Err()
				return
			}
			leaves, err := expandParsed(ctx, album, codec, language, catalog)
			if err != nil {
				errs[index] = err
				cancel()
				return
			}
			results[index] = leaves
		}(index, album)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil && !errors.Is(err, context.Canceled) {
			return nil, err
		}
	}
	if parentCtx.Err() != nil {
		return nil, parentCtx.Err()
	}
	leaves := []jobs.Leaf{}
	for _, part := range results {
		leaves = append(leaves, part...)
	}
	return leaves, nil
}

func followAppleRedirect(ctx context.Context, rawURL string, catalog Catalog) (*ParsedURL, error) {
	if !IsAppleHost(rawURL) {
		return nil, nil
	}
	realURL, err := catalog.RealURL(ctx, rawURL)
	if err != nil {
		return nil, err
	}
	return ParseAppleMusicURL(realURL), nil
}

func Expand(ctx context.Context, rawURL, codec, language string, catalog Catalog) ([]jobs.Leaf, error) {
	cleaned := strings.TrimSpace(rawURL)
	if !strings.HasPrefix(cleaned, "https://") {
		return nil, ResolveError{fmt.Sprintf("%q is not an https:// URL, so it was refused without being sent anywhere", rawURL)}
	}
	parsed := ParseAppleMusicURL(cleaned)
	var err error
	if parsed == nil {
		parsed, err = followAppleRedirect(ctx, cleaned, catalog)
		if err != nil {
			return nil, err
		}
	}
	if parsed == nil {
		return nil, ResolveError{fmt.Sprintf("%s is not an Apple Music URL; nothing was fetched for it", cleaned)}
	}
	return expandParsed(ctx, parsed, codec, language, catalog)
}

func ParentTypes() []string {
	values := []string{"song", "album", "artist", "playlist", "music-video"}
	sort.Strings(values)
	return values
}
