package library

import (
	"path/filepath"
	"reflect"
	"testing"
)

func TestFindDuplicateLooseAcrossRootsAndExactOutputPath(t *testing.T) {
	base := t.TempDir()
	rootA := filepath.Join(base, "a")
	rootB := filepath.Join(base, "b")
	writeFile(t, filepath.Join(rootA, "First Artist", "Album", "1-01 Song.m4a"))
	writeFile(t, filepath.Join(rootB, "Second Artist", "Album", "01. Song.m4a"))
	scan, err := ScanRoots(rootA, rootB)
	if err != nil {
		t.Fatal(err)
	}

	hit, err := FindDuplicate(scan, "Album", "Song", "First Artist", "loose")
	if err != nil {
		t.Fatal(err)
	}
	if hit == nil {
		t.Fatal("expected duplicate")
	}
	wantMatched := []string{"First Artist/Album", "Second Artist/Album"}
	if !reflect.DeepEqual(hit.Matched, wantMatched) {
		t.Fatalf("Matched = %#v, want %#v", hit.Matched, wantMatched)
	}
	wantResolved := []string{
		filepath.Join(rootA, "First Artist/Album"),
		filepath.Join(rootB, "Second Artist/Album"),
	}
	if !reflect.DeepEqual(hit.Resolved, wantResolved) {
		t.Fatalf("Resolved = %#v, want %#v", hit.Resolved, wantResolved)
	}
}

func TestFindDuplicateStrictArtistUsesTrackPrefixStripping(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "music")
	writeFile(t, filepath.Join(root, "& nyankobrq", "Album", "1-01 Song.m4a"))
	writeFile(t, filepath.Join(root, "Other Artist", "Album", "1-01 Song.m4a"))
	scan, err := ScanRoots(root)
	if err != nil {
		t.Fatal(err)
	}

	hit, err := FindDuplicate(scan, "Album", "Song", "429 & nyankobrq", "strict")
	if err != nil {
		t.Fatal(err)
	}
	if hit == nil {
		t.Fatal("expected strict artist hit")
	}
	if !reflect.DeepEqual(hit.Matched, []string{"& nyankobrq/Album"}) {
		t.Fatalf("Matched = %#v", hit.Matched)
	}

	hit, err = FindDuplicate(scan, "Album", "Song", "Other Artist", "strict")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(hit.Matched, []string{"Other Artist/Album"}) {
		t.Fatalf("Matched = %#v", hit.Matched)
	}
}

func TestJoinRootRelMatchesPathlibJoining(t *testing.T) {
	tests := [][3]string{
		{".", "Artist/Album", "Artist/Album"},
		{"..", "Artist/Album", "../Artist/Album"},
		{"a", "Artist/Album", "a/Artist/Album"},
		{"/", "Artist/Album", "/Artist/Album"},
		{"//a", "Artist/Album", "//a/Artist/Album"},
		{"/a", ".", "/a"},
	}
	for _, test := range tests {
		if got := joinRootRel(test[0], test[1]); got != test[2] {
			t.Errorf("joinRootRel(%q, %q) = %q, want %q", test[0], test[1], got, test[2])
		}
	}
}

func TestFindDuplicateRefusesUnusableKeysAndScope(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "music")
	writeFile(t, filepath.Join(root, "Artist", "Album", "....m4a"))
	scan, err := ScanRoots(root)
	if err != nil {
		t.Fatal(err)
	}

	for _, args := range [][3]string{
		{"", "Song", "Artist"},
		{"Album", "...", "Artist"},
	} {
		hit, err := FindDuplicate(scan, args[0], args[1], args[2], "loose")
		if err != nil {
			t.Fatal(err)
		}
		if hit != nil {
			t.Fatalf("unusable key hit: %#v", hit)
		}
	}

	if hit, err := FindDuplicate(scan, "Album", "Song", "", "strict"); err != nil || hit != nil {
		t.Fatalf("strict without artist = (%#v, %v), want nil nil", hit, err)
	}
	if _, err := FindDuplicate(scan, "Album", "Song", "Artist", "bogus"); err == nil {
		t.Fatal("invalid scope accepted")
	}
}
