package config

import (
	"strings"
	"testing"
)

func validEnv() map[string]string {
	return map[string]string{
		"AMD_PASSWORD":       "secret",
		"AMD_LIBRARY_ROOTS":  "/music,/archive",
		"AMD_SESSION_SECRET": "abcdefghijklmnopabcdefghijklmnop",
	}
}

func TestLoadDefaults(t *testing.T) {
	settings, err := LoadFrom(validEnv())
	if err != nil {
		t.Fatal(err)
	}
	if settings.Bind != DefaultBind || settings.Port != DefaultPort || settings.WrapperPort != DefaultWrapperPort {
		t.Fatalf("network defaults mismatch: %#v", settings)
	}
	if settings.WrapperLanes != 1 || settings.RipConcurrency != 4 || settings.DBPath != DefaultDBPath {
		t.Fatalf("runtime defaults mismatch: %#v", settings)
	}
	if got := len(settings.LibraryRoots); got != 2 || settings.LibraryRoots[0] != "/music" || settings.LibraryRoots[1] != "/archive" {
		t.Fatalf("library roots = %#v", settings.LibraryRoots)
	}
	if !settings.CodecFallback || settings.M3U8Concurrency != 0 || settings.DedupArtistScope != "loose" {
		t.Fatalf("optional defaults mismatch: %#v", settings)
	}
	if settings.AdapterMode != "python" || settings.AdapterNode == "" || settings.AdapterTSEntry == "" || settings.AdapterTSRoot != "/music" || settings.AdapterTSWrapper == "" || settings.AdapterTSLanguage == "" {
		t.Fatalf("adapter defaults mismatch: %#v", settings)
	}
}

func TestLoadValidationOrderAndRequiredValues(t *testing.T) {
	if _, err := LoadFrom(map[string]string{}); err == nil || !strings.Contains(err.Error(), "AMD_PASSWORD") {
		t.Fatalf("password error = %v", err)
	}
	if _, err := LoadFrom(map[string]string{"AMD_PASSWORD": "secret"}); err == nil || !strings.Contains(err.Error(), "AMD_LIBRARY_ROOTS") {
		t.Fatalf("roots error = %v", err)
	}
}

func TestLoadRejectsInvalidValues(t *testing.T) {
	cases := map[string]map[string]string{
		"artist scope":          {"AMD_DEDUP_ARTIST_SCOPE": "bogus"},
		"wrapper lanes zero":    {"AMD_WRAPPER_LANES": "0"},
		"wrapper lanes ceiling": {"AMD_WRAPPER_LANES": "11"},
		"rip concurrency":       {"AMD_RIP_CONCURRENCY": "0"},
		"m3u8 concurrency":      {"AMD_M3U8_CONCURRENCY": "17"},
		"boolean spelling":      {"AMD_CODEC_FALLBACK": "perhaps"},
		"port":                  {"AMD_PORT": "65536"},
		"short secret":          {"AMD_SESSION_SECRET": "abcdefghijklmnop"},
		"low entropy secret":    {"AMD_SESSION_SECRET": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		"public wrapper host":   {"AMD_WRAPPER_HOST": "0.0.0.0"},
		"adapter mode":          {"AMD_ADAPTER_MODE": "bogus"},
	}
	for name, extra := range cases {
		t.Run(name, func(t *testing.T) {
			env := validEnv()
			for key, value := range extra {
				env[key] = value
			}
			if _, err := LoadFrom(env); err == nil {
				t.Fatal("invalid value accepted")
			}
		})
	}
}

func TestAmcoreTSRejectsMultipleWrapperLanes(t *testing.T) {
	env := validEnv()
	env["AMD_ADAPTER_MODE"] = "amcore-ts"
	env["AMD_WRAPPER_LANES"] = "2"
	if _, err := LoadFrom(env); err == nil || !strings.Contains(err.Error(), "AMD_WRAPPER_LANES") {
		t.Fatalf("lane error = %v", err)
	}
}

func TestWrapperHostAcceptsLoopbackSpellings(t *testing.T) {
	for _, host := range []string{"127.0.0.1", "127.0.0.2", "::1", "[::1]", "localhost"} {
		t.Run(host, func(t *testing.T) {
			env := validEnv()
			env["AMD_WRAPPER_HOST"] = host
			if _, err := LoadFrom(env); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSessionSecretLengthCountsCharactersNotBytes(t *testing.T) {
	env := validEnv()
	env["AMD_SESSION_SECRET"] = "あいうえおかきくあいうえおかきくあいうえおかきくあいうえおかきく"
	settings, err := LoadFrom(env)
	if err != nil {
		t.Fatal(err)
	}
	if string(settings.SessionSecret) != env["AMD_SESSION_SECRET"] {
		t.Fatalf("secret changed: %q", settings.SessionSecret)
	}
}

func TestPythonIntegerSpellings(t *testing.T) {
	cases := []struct {
		key   string
		raw   string
		value int
	}{
		{"AMD_PORT", "８０８０", 8080},
		{"AMD_PORT", "𝟠𝟘𝟠𝟘", 8080},
		{"AMD_PORT", "8_080", 8080},
		{"AMD_PORT", " 8080\u2003", 8080},
		{"AMD_WRAPPER_LANES", "２", 2},
		{"AMD_RIP_CONCURRENCY", "1_2", 12},
		{"AMD_M3U8_CONCURRENCY", "١٦", 16},
	}
	for _, testCase := range cases {
		t.Run(testCase.key+"/"+testCase.raw, func(t *testing.T) {
			env := validEnv()
			env[testCase.key] = testCase.raw
			settings, err := LoadFrom(env)
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]int{
				"AMD_PORT":             settings.Port,
				"AMD_WRAPPER_LANES":    settings.WrapperLanes,
				"AMD_RIP_CONCURRENCY":  settings.RipConcurrency,
				"AMD_M3U8_CONCURRENCY": settings.M3U8Concurrency,
			}[testCase.key]
			if got != testCase.value {
				t.Fatalf("parsed value = %d, want %d", got, testCase.value)
			}
		})
	}

	for _, raw := range []string{"_1", "1_", "1__2", "²"} {
		t.Run("invalid/"+raw, func(t *testing.T) {
			env := validEnv()
			env["AMD_PORT"] = raw
			if _, err := LoadFrom(env); err == nil {
				t.Fatal("invalid Python integer spelling accepted")
			}
		})
	}
}

func TestLoadBooleanSpellingsAndGeneratedSecret(t *testing.T) {
	env := validEnv()
	delete(env, "AMD_SESSION_SECRET")
	env["AMD_CODEC_FALLBACK"] = "off"
	settings, err := LoadFrom(env)
	if err != nil {
		t.Fatal(err)
	}
	if settings.CodecFallback {
		t.Fatal("off was not parsed as false")
	}
	if len(settings.SessionSecret) != MinSessionSecretChars {
		t.Fatalf("generated secret length = %d", len(settings.SessionSecret))
	}
}
