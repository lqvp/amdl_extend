package library

import (
	"fmt"
	"sort"
	"strings"
)

const (
	ArtistScopeLoose  = "loose"
	ArtistScopeStrict = "strict"
)

type DuplicateHit struct {
	Matched  []string
	Resolved []string
}

func FindDuplicate(scan *LibraryScan, albumName, trackTitle, artistName, artistScope string) (*DuplicateHit, error) {
	if artistScope != ArtistScopeLoose && artistScope != ArtistScopeStrict {
		return nil, fmt.Errorf("artist_scope must be one of [loose strict], got %q", artistScope)
	}

	titleKey := Normalize(trackTitle, true)
	scopeKey := AlbumKey(albumName)
	if titleKey == "" || scopeKey == "" {
		return nil, nil
	}

	candidates := scan.ByName[scopeKey]
	if artistScope == ArtistScopeStrict {
		candidates = candidatesByArtist(candidates, artistName)
	}

	var hits []AlbumDir
	for _, candidate := range candidates {
		if _, ok := candidate.TrackKeys[titleKey]; ok {
			hits = append(hits, candidate)
		}
	}
	if len(hits) == 0 {
		return nil, nil
	}

	hit := &DuplicateHit{
		Matched:  make([]string, 0, len(hits)),
		Resolved: make([]string, 0, len(hits)),
	}
	for _, candidate := range hits {
		hit.Matched = append(hit.Matched, candidate.RelPath)
		hit.Resolved = append(hit.Resolved, joinRootRel(scan.Roots[candidate.RootIndex], candidate.RelPath))
	}
	sort.Strings(hit.Matched)
	sort.Strings(hit.Resolved)
	return hit, nil
}

func candidatesByArtist(candidates []AlbumDir, artistName string) []AlbumDir {
	if artistName == "" {
		return nil
	}
	artistKey := Normalize(artistName, true)
	if artistKey == "" {
		return nil
	}
	var filtered []AlbumDir
	for _, candidate := range candidates {
		if candidate.Artist != nil && Normalize(*candidate.Artist, true) == artistKey {
			filtered = append(filtered, candidate)
		}
	}
	return filtered
}

func joinRootRel(root, relpath string) string {
	if relpath == rootScope || relpath == "" {
		return root
	}
	if root == "." {
		return relpath
	}
	if strings.HasSuffix(root, "/") {
		return root + relpath
	}
	return root + "/" + relpath
}
