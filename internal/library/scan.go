package library

import (
	"fmt"
	"os"
	"sort"
	"strings"
)

const rootScope = "."

type AlbumDir struct {
	RootIndex    int
	RelPath      string
	Name         string
	Artist       *string
	TrackKeys    map[string]struct{}
	TrackNames   []string
	TrackDisplay map[string]map[string]struct{}
}

type LibraryScan struct {
	Roots     []string
	Reachable []bool
	Albums    []AlbumDir
	ByName    map[string][]AlbumDir
}

func (scan *LibraryScan) Degraded() []string {
	degraded := []string{}
	for index, root := range scan.Roots {
		if index < len(scan.Reachable) && !scan.Reachable[index] {
			degraded = append(degraded, root)
		}
	}
	return degraded
}

func (scan *LibraryScan) PerRoot() []int {
	counts := make([]int, len(scan.Roots))
	for _, album := range scan.Albums {
		if album.RootIndex >= 0 && album.RootIndex < len(counts) {
			counts[album.RootIndex]++
		}
	}
	return counts
}

func ScanRoots(roots ...string) (*LibraryScan, error) {
	rootPaths := make([]string, len(roots))
	for index, root := range roots {
		rootPaths[index] = purePosixPath(root)
	}

	scan := &LibraryScan{
		Roots:     rootPaths,
		Reachable: make([]bool, 0, len(rootPaths)),
		ByName:    make(map[string][]AlbumDir),
	}
	for index, root := range rootPaths {
		info, err := os.Stat(root)
		reachable := err == nil && info.IsDir()
		scan.Reachable = append(scan.Reachable, reachable)
		if !reachable {
			continue
		}
		albums, err := walkRoot(index, root)
		if err != nil {
			return nil, err
		}
		for _, album := range albums {
			scan.Albums = append(scan.Albums, album)
			if album.RelPath == rootScope {
				continue
			}
			key := AlbumKey(album.Name)
			scan.ByName[key] = append(scan.ByName[key], album)
		}
	}
	return scan, nil
}

// purePosixPath applies the lexical cleanup pathlib performs when a caller
// passes a string to scan_roots: repeated separators and "." components are
// dropped, while ".." is left alone. This is not filepath.Clean and never
// resolves either symlinks or dot-dot components.
func purePosixPath(root string) string {
	if root == "" {
		return "."
	}
	slashes := 0
	for slashes < len(root) && root[slashes] == '/' {
		slashes++
	}
	prefix := ""
	if slashes == 1 || slashes >= 3 {
		prefix = "/"
	} else if slashes == 2 {
		prefix = "//"
	}

	parts := make([]string, 0, strings.Count(root, "/")+1)
	for _, part := range strings.Split(root, "/") {
		if part == "" || part == "." {
			continue
		}
		parts = append(parts, part)
	}
	joined := strings.Join(parts, "/")
	if joined == "" {
		if prefix != "" {
			return prefix
		}
		return "."
	}
	return prefix + joined
}

func walkRoot(rootIndex int, root string) ([]AlbumDir, error) {
	prefix := root
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	var albums []AlbumDir
	var walk func(dir string) error
	walk = func(dir string) error {
		entries, err := os.ReadDir(dir)
		if err != nil {
			// Python os.walk skips unreadable directories unless an onerror callback is
			// installed. A bad subtree must not make the other roots invisible to dedup.
			return nil
		}

		var audio []string
		var subdirs []string
		for _, entry := range entries {
			path := joinPath(dir, entry.Name())
			isDir := entry.IsDir()
			isSymlink := entry.Type()&os.ModeSymlink != 0
			if isSymlink {
				info, statErr := os.Stat(path)
				if statErr == nil {
					isDir = info.IsDir()
				}
			}

			if isDir {
				// os.walk(followlinks=False) lists symlinked directories but does not descend.
				if !isSymlink {
					subdirs = append(subdirs, path)
				}
				continue
			}
			if IsAudioFile(entry.Name()) {
				audio = append(audio, entry.Name())
			}
		}

		if len(audio) > 0 {
			relpath, err := relativePath(dir, root, prefix)
			if err != nil {
				return err
			}
			sort.Strings(audio)
			albums = append(albums, albumDir(rootIndex, relpath, audio))
		}

		for _, subdir := range subdirs {
			if err := walk(subdir); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(root); err != nil {
		return nil, err
	}
	return albums, nil
}

func albumDir(rootIndex int, relpath string, audio []string) AlbumDir {
	keys := make(map[string]struct{}, len(audio))
	labels := make(map[string]map[string]struct{}, len(audio))
	for _, name := range audio {
		key := Normalize(name, true)
		keys[key] = struct{}{}
		if key == "" {
			continue
		}
		if labels[key] == nil {
			labels[key] = make(map[string]struct{})
		}
		labels[key][displayLabel(name)] = struct{}{}
	}

	parts := []string{}
	if relpath != rootScope {
		parts = strings.Split(relpath, "/")
	}
	name := ""
	if len(parts) > 0 {
		name = parts[len(parts)-1]
	}
	return AlbumDir{
		RootIndex:    rootIndex,
		RelPath:      relpath,
		Name:         name,
		Artist:       artistFromParts(parts),
		TrackKeys:    keys,
		TrackNames:   append([]string(nil), audio...),
		TrackDisplay: labels,
	}
}

func joinPath(dir, name string) string {
	if strings.HasSuffix(dir, "/") {
		return dir + name
	}
	return dir + "/" + name
}

func relativePath(dirpath, root, prefix string) (string, error) {
	if dirpath == root {
		return rootScope, nil
	}
	if !strings.HasPrefix(dirpath, prefix) {
		return "", fmt.Errorf("%q is not below the scanned root %q; the root and walked paths must both be unresolved", dirpath, root)
	}
	return strings.TrimPrefix(dirpath, prefix), nil
}

func artistFromParts(parts []string) *string {
	if len(parts) < 2 {
		return nil
	}
	artist := parts[len(parts)-2]
	return &artist
}

func displayLabel(filename string) string {
	if dot := strings.LastIndexByte(filename, '.'); dot > 0 {
		return filename[:dot]
	}
	return filename
}
