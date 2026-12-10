package library

import "testing"

func TestNormalizeGoldenCases(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		trackKey string
		albumKey string
	}{
		{"rendered track number", "1-01 Caribbean Blue.m4a", "caribbean blue", "1-01 caribbean blue"},
		{"playlist index is not an extension", "01. Artist - Title", "artist - title", "01. artist - title"},
		{"one digit prefix", "1. Title", "title", "1. title"},
		{"four digit year kept", "1979 - Song", "1979 - song", "1979 - song"},
		{"rendered year kept", "01-1979 - Song", "1979 - song", "01-1979 - song"},
		{"fullwidth digits and dot", "０１．Artist - Title", "artist - title", "01.artist - title"},
		{"fullwidth slash is a title character", "01. A／B.m4a", "a/b", "01. a/b"},
		{"ellipsis does not disappear", "13. …to mo da ti _.m4a", "...to mo da ti _", "13. ...to mo da ti _"},
		{"leading ascii dots survive", "04. ...And Then.m4a", "...and then", "04. ...and then"},
		{"normalize is not idempotent", "1-01 1 a.m. (feat. X).m4a", "1 a.m. (feat. x)", "1-01 1 a.m. (feat. x)"},
		{"punctuation only is unusable", "...", "", ""},
		{"fullwidth latin folds", "ＡＢＣ Title.m4a", "abc title", "abc title"},
		{"interior dots survive", "Song. Pt. 2.m4a", "song. pt. 2", "song. pt. 2"},
		{"leading dot is not an extension", ".m4a", ".m4a", ".m4a"},
		{"album leading digits are kept", "4pi", "4pi", "4pi"},
		{"album ordinal is kept", "1st EP", "1st ep", "1st ep"},
		{"third numeric group stays", "1-01-02 Title", "02 title", "1-01-02 title"},
		{"separator padding", "1 - 01 - Title", "title", "1 - 01 - title"},
		{"three digit track number", "197 Title", "title", "197 title"},
		{"fullwidth extension structure", "Song．Ｍ４Ａ", "song", "song"},
		{"whitespace squeezed", "  A   B  ", "a b", "a b"},
		{"empty input unusable", "", "", ""},
		{"prefix only unusable", "1-01 ", "", "1-01"},
		{"prefix punctuation only unusable", "1-01 ...", "", "1-01 ..."},
		{"unicode decimal digits are track numbers", "١. Title", "title", "١. title"},
		{"unicode digit pair is a track number", "١-٢ Title", "title", "١-٢ title"},
		{"file separator is legacy whitespace", "A\x1cB", "a b", "a b"},
		{"unicode whitespace in prefix", "١\u2000Title", "title", "١ title"},
		{"decomposed accent", "Cafe\u0301", "café", "café"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := Normalize(test.input, true); got != test.trackKey {
				t.Fatalf("Normalize(%q, true) = %q, want %q", test.input, got, test.trackKey)
			}
			if got := Normalize(test.input, false); got != test.albumKey {
				t.Fatalf("Normalize(%q, false) = %q, want %q", test.input, got, test.albumKey)
			}
		})
	}
}

func TestAudioFileAndStem(t *testing.T) {
	tests := []struct {
		input string
		stem  string
		audio bool
	}{
		{"Song.m4a", "Song", true},
		{"Song.M4A", "Song", true},
		{"album/01. Track.flac", "album/01. Track", true},
		{"01. A／B.m4a", "01. A／B", true},
		{"01. Artist - Title", "01. Artist - Title", false},
		{".m4a", ".m4a", false},
		{".hidden", ".hidden", false},
		{"cover.jpg", "cover.jpg", false},
		{"dl.part", "dl.part", false},
		{"no-extension", "no-extension", false},
	}
	for _, test := range tests {
		if got := StemOf(test.input); got != test.stem {
			t.Errorf("StemOf(%q) = %q, want %q", test.input, got, test.stem)
		}
		if got := IsAudioFile(test.input); got != test.audio {
			t.Errorf("IsAudioFile(%q) = %v, want %v", test.input, got, test.audio)
		}
	}
}

func TestInvalidUTF8BytesRemainDistinct(t *testing.T) {
	first := Normalize("a\xff.m4a", true)
	second := Normalize("a\xfe.m4a", true)
	if first == "" || second == "" {
		t.Fatalf("invalid byte keys must survive when the name has alphanumeric text: %q / %q", first, second)
	}
	if first == second {
		t.Fatalf("distinct invalid bytes collapsed to one key %q", first)
	}

	literalEscape := Normalize("a\U000f0000\U0000e0ff.m4a", true)
	if literalEscape == first || literalEscape == second {
		t.Fatalf("literal private-use characters collided with escaped invalid bytes: %q", literalEscape)
	}
}
