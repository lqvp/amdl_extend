package library

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

var audioExts = map[string]struct{}{
	".m4a":  {},
	".mp4":  {},
	".m4b":  {},
	".flac": {},
	".aac":  {},
	".ec3":  {},
	".ac3":  {},
	".wav":  {},
	".ogg":  {},
	".opus": {},
}

// The same prefix shape as hub/normalize.py: one or two numeric groups of at
// most three digits. A four-digit year is deliberately not a track number.
// Python's \d and \s are Unicode-aware; Go's \d and \s are ASCII-only, so both
// classes are spelled out. In particular U+001C..U+001F are whitespace to
// Python even though unicode.IsSpace does not treat them as spaces.
const pythonWhitespaceClass = `[\t\n\v\f\r \x1c-\x1f\x{0085}\x{00a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}]`

var trackPrefixRE = regexp.MustCompile(
	`^(\p{Nd}{1,3}(` +
		pythonWhitespaceClass + `*[.\-_]` + pythonWhitespaceClass + `*|` +
		pythonWhitespaceClass + `+)){1,2}`,
)

func audioBase(filename string) (string, bool) {
	dot := strings.LastIndexByte(filename, '.')
	if dot <= 0 {
		return "", false
	}
	base := filename[:dot]
	ext := cases.Fold().String(filename[dot:])
	if _, ok := audioExts[ext]; !ok {
		return "", false
	}
	return base, true
}

func IsAudioFile(name string) bool {
	_, ok := audioBase(name)
	return ok
}

func StemOf(filename string) string {
	base, ok := audioBase(filename)
	if !ok {
		return filename
	}
	return base
}

func Normalize(name string, stripTrackPrefix bool) string {
	key := norm.NFKC.String(escapeInvalidUTF8(name))
	key = cases.Fold().String(key)
	key = StemOf(key)
	if stripTrackPrefix {
		key = trackPrefixRE.ReplaceAllString(key, "")
	}
	key = squeezeWhitespace(key)
	for _, char := range key {
		if unicode.IsLetter(char) || unicode.IsDigit(char) || unicode.IsNumber(char) {
			return key
		}
	}
	return ""
}

func AlbumKey(name string) string {
	return Normalize(name, false)
}

func squeezeWhitespace(value string) string {
	var builder strings.Builder
	builder.Grow(len(value))
	pendingSpace := false
	wrote := false
	for _, char := range value {
		if isPythonWhitespace(char) {
			if wrote {
				pendingSpace = true
			}
			continue
		}
		if pendingSpace {
			builder.WriteByte(' ')
			pendingSpace = false
		}
		builder.WriteRune(char)
		wrote = true
	}
	return builder.String()
}

// escapeInvalidUTF8 preserves distinct undecodable filename bytes instead of
// letting Unicode normalization collapse them all to U+FFFD. Python gets this
// uniqueness from os.listdir's surrogateescape strings. The escape is internal
// only: U+F0000 is the introducer, literal introducers are doubled, and byte n
// is represented as U+E000+n after the introducer.
func escapeInvalidUTF8(value string) string {
	if utf8.ValidString(value) && !strings.ContainsRune(value, '\U000f0000') {
		return value
	}
	var escaped strings.Builder
	escaped.Grow(len(value))
	for len(value) > 0 {
		char, width := utf8.DecodeRuneInString(value)
		if char == utf8.RuneError && width == 1 {
			escaped.WriteRune('\U000f0000')
			escaped.WriteRune(0xe000 + rune(value[0]))
			value = value[1:]
			continue
		}
		if char == '\U000f0000' {
			escaped.WriteRune(char)
		}
		escaped.WriteRune(char)
		value = value[width:]
	}
	return escaped.String()
}

func isPythonWhitespace(char rune) bool {
	if char >= 0x09 && char <= 0x0d {
		return true
	}
	if char >= 0x1c && char <= 0x1f {
		return true
	}
	switch char {
	case ' ', 0x85, 0xa0, 0x1680, 0x2028, 0x2029, 0x202f, 0x205f, 0x3000:
		return true
	}
	return char >= 0x2000 && char <= 0x200a
}
