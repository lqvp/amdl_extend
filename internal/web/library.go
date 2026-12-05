package web

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strings"
	"syscall"

	"github.com/lqvp/amdl_extend/internal/library"
)

func (server *Server) statsAPI(writer http.ResponseWriter, request *http.Request) {
	if !server.requireJobs(writer) {
		return
	}
	snapshot, err := server.jobs.Stats()
	if err != nil {
		writeError(writer, 500, err.Error(), nil)
		return
	}
	poolRunning, poolLimit := 0, server.settings.RipConcurrency
	if server.deps.PoolStatus != nil {
		poolRunning, poolLimit = server.deps.PoolStatus()
	}
	lanesRunning, lanesTotal := 0, 1
	if server.deps.LaneStatus != nil {
		lanesRunning, lanesTotal = server.deps.LaneStatus()
	}
	var albums any
	scanning := true
	if server.deps.LibrarySnapshot != nil {
		if scan := server.deps.LibrarySnapshot(); scan != nil {
			albums = len(scan.Albums)
			scanning = false
		}
	}
	writeJSON(writer, 200, map[string]any{
		"counts": snapshot["counts"], "throughput": snapshot["throughput"], "per_minute": snapshot["per_minute"],
		"pool":    map[string]any{"ripping": poolRunning, "limit": poolLimit},
		"lanes":   map[string]any{"running": lanesRunning, "total": lanesTotal},
		"disk":    diskUsage(server.settings.LibraryRoots[0]),
		"library": map[string]any{"albums": albums, "scanning": scanning},
	})
}

func diskUsage(root string) any {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(root, &stat); err != nil {
		return nil
	}
	total := int64(stat.Blocks) * stat.Bsize
	free := int64(stat.Bfree) * stat.Bsize
	return map[string]any{"total": total, "used": total - free, "free": free}
}

func (server *Server) scanForRead(ctx context.Context) (*library.LibraryScan, error) {
	if server.deps.LibraryCurrent == nil {
		return nil, errLibraryUnavailable
	}
	return server.deps.LibraryCurrent(ctx)
}

var errLibraryUnavailable = errors.New("library scan is unavailable")

func albumPath(scan *library.LibraryScan, album library.AlbumDir) string {
	root := scan.Roots[album.RootIndex]
	if album.RelPath == "." || album.RelPath == "" {
		return root
	}
	if strings.HasSuffix(root, "/") {
		return root + album.RelPath
	}
	return root + "/" + album.RelPath
}

func albumPayload(scan *library.LibraryScan, album library.AlbumDir) map[string]any {
	return map[string]any{
		"name": album.Name, "artist": album.Artist, "root": scan.Roots[album.RootIndex],
		"relpath": album.RelPath, "path": albumPath(scan, album), "tracks": len(album.TrackKeys),
	}
}

func (server *Server) libraryListing(ctx context.Context, search string) (map[string]any, error) {
	scan, err := server.scanForRead(ctx)
	if err != nil {
		return nil, err
	}
	albums := make([]map[string]any, 0, len(scan.Albums))
	for _, album := range scan.Albums {
		albums = append(albums, albumPayload(scan, album))
	}
	query := strings.ToLower(strings.TrimSpace(search))
	filtered := make([]map[string]any, 0, len(albums))
	artists := map[string]bool{}
	for _, album := range albums {
		name, _ := album["name"].(string)
		path, _ := album["path"].(string)
		artist := ""
		if pointer, ok := album["artist"].(*string); ok && pointer != nil {
			artist = *pointer
		}
		matched := query == "" || strings.Contains(strings.ToLower(name), query) || strings.Contains(strings.ToLower(artist), query) || strings.Contains(strings.ToLower(path), query)
		if matched {
			filtered = append(filtered, album)
			if artist != "" {
				artists[artist] = true
			}
		}
	}
	artistList := make([]string, 0, len(artists))
	for artist := range artists {
		artistList = append(artistList, artist)
	}
	sort.Strings(artistList)
	return map[string]any{
		"roots": scan.Roots, "degraded_roots": scan.Degraded(), "per_root": scan.PerRoot(),
		"total_albums": len(albums), "search": search, "albums": filtered, "artists": artistList,
	}, nil
}

func (server *Server) libraryAlbums(writer http.ResponseWriter, request *http.Request) {
	listing, err := server.libraryListing(request.Context(), request.URL.Query().Get("q"))
	if err != nil {
		writeError(writer, 500, err.Error(), nil)
		return
	}
	writeJSON(writer, 200, listing)
}

func (server *Server) libraryArtists(writer http.ResponseWriter, request *http.Request) {
	listing, err := server.libraryListing(request.Context(), request.URL.Query().Get("q"))
	if err != nil {
		writeError(writer, 500, err.Error(), nil)
		return
	}
	writeJSON(writer, 200, map[string]any{"artists": listing["artists"]})
}

func (server *Server) libraryScan(writer http.ResponseWriter, request *http.Request) {
	if server.deps.LibraryRefresh == nil {
		writeError(writer, 503, "library scan is unavailable", nil)
		return
	}
	scan, err := server.deps.LibraryRefresh(request.Context())
	if err != nil {
		writeError(writer, 500, err.Error(), nil)
		return
	}
	writeJSON(writer, 200, map[string]any{
		"roots": scan.Roots, "degraded_roots": scan.Degraded(), "per_root": scan.PerRoot(), "albums": len(scan.Albums),
	})
}

type duplicateGroupKey struct {
	album string
	track string
}

type duplicateDirectory struct {
	path       string
	albumName  string
	trackNames map[string]bool
}

func duplicateCandidates(scan *library.LibraryScan) []map[string]any {
	groups := map[duplicateGroupKey]map[string]*duplicateDirectory{}
	for _, album := range scan.Albums {
		albumKey := library.AlbumKey(album.Name)
		if albumKey == "" {
			continue
		}
		path := albumPath(scan, album)
		for titleKey := range album.TrackKeys {
			if titleKey == "" {
				continue
			}
			key := duplicateGroupKey{album: albumKey, track: titleKey}
			if groups[key] == nil {
				groups[key] = map[string]*duplicateDirectory{}
			}
			directory := groups[key][path]
			if directory == nil {
				directory = &duplicateDirectory{path: path, albumName: album.Name, trackNames: map[string]bool{}}
				groups[key][path] = directory
			}
			labels := album.TrackDisplay[titleKey]
			if len(labels) == 0 {
				directory.trackNames[titleKey] = true
			} else {
				for label := range labels {
					directory.trackNames[label] = true
				}
			}
		}
	}
	candidates := []map[string]any{}
	for key, directories := range groups {
		if len(directories) < 2 {
			continue
		}
		rows := make([]*duplicateDirectory, 0, len(directories))
		for _, directory := range directories {
			rows = append(rows, directory)
		}
		sort.Slice(rows, func(i, j int) bool { return rows[i].path < rows[j].path })
		matches := make([]map[string]any, 0, len(rows))
		albumNames := []string{}
		trackNames := []string{}
		for _, directory := range rows {
			names := make([]string, 0, len(directory.trackNames))
			for name := range directory.trackNames {
				names = append(names, name)
			}
			sort.Strings(names)
			trackName := names[0]
			matches = append(matches, map[string]any{"path": directory.path, "album_name": directory.albumName, "track_name": trackName})
			albumNames = append(albumNames, directory.albumName)
			trackNames = append(trackNames, trackName)
		}
		sort.Strings(albumNames)
		sort.Strings(trackNames)
		candidates = append(candidates, map[string]any{
			"album_name": albumNames[0], "track_name": trackNames[0],
			"normalized_album": key.album, "normalized_track": key.track,
			"directories": matches, "directory_count": len(matches),
		})
	}
	sort.Slice(candidates, func(i, j int) bool {
		left, right := candidates[i], candidates[j]
		if left["normalized_album"] == right["normalized_album"] {
			return left["normalized_track"].(string) < right["normalized_track"].(string)
		}
		return left["normalized_album"].(string) < right["normalized_album"].(string)
	})
	return candidates
}

func (server *Server) libraryDuplicates(writer http.ResponseWriter, request *http.Request) {
	scan, err := server.scanForRead(request.Context())
	if err != nil {
		writeError(writer, 500, err.Error(), nil)
		return
	}
	candidates := duplicateCandidates(scan)
	warning := "Candidates are based on normalized album and track names. Matching names do not prove that files are the same release; review the listed paths. This report is read-only and never deletes files."
	if degraded := scan.Degraded(); len(degraded) != 0 {
		warning += " Unreadable roots were omitted: " + strings.Join(degraded, ", ") + "."
	}
	writeJSON(writer, 200, map[string]any{
		"roots": scan.Roots, "degraded_roots": scan.Degraded(), "warning": warning,
		"candidate_count": len(candidates), "candidates": candidates,
	})
}
