package config

import (
	"crypto/rand"
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	DefaultBind              = "0.0.0.0"
	DefaultPort              = 8080
	DefaultWrapperHost       = "127.0.0.1"
	DefaultWrapperPort       = 12340
	DefaultWrapperBinary     = "/usr/local/bin/wrapper-lite-qemu"
	DefaultWrapperBaseDir    = "/data/wrapper"
	DefaultWrapperLanes      = 1
	MaxWrapperLanes          = 10
	DefaultDBPath            = "/data/hub.db"
	DefaultRipConcurrency    = 4
	DefaultAdapterSocket     = "/data/adapter.sock"
	DefaultAdapterPython     = "/opt/venv/bin/python"
	DefaultAdapterMode       = "python"
	DefaultAdapterNode       = "/usr/local/bin/node"
	DefaultAdapterTSEntry    = "/app/adapter-ts/dist/server.js"
	DefaultAdapterTSWrapper  = "/app/adapter-ts/dist/wrapper.js"
	DefaultAdapterTSLanguage = "ja"
	DefaultVendorConfig      = "AppleMusicDecrypt/config.toml"
	MinSessionSecretChars    = 32
	MinSecretDistinctChar    = 8
	MinPort                  = 1
	MaxPort                  = 65535
)

type Settings struct {
	Password          string
	Bind              string
	Port              int
	LibraryRoots      []string
	WrapperBinary     string
	WrapperBaseDir    string
	WrapperHost       string
	WrapperPort       int
	WrapperLanes      int
	RipConcurrency    int
	DedupArtistScope  string
	DBPath            string
	SessionSecret     []byte
	NotifyWebhookURL  string
	M3U8Concurrency   int
	CodecFallback     bool
	AdapterSocket     string
	AdapterPython     string
	AdapterMode       string
	AdapterNode       string
	AdapterTSEntry    string
	AdapterTSRoot     string
	AdapterTSWrapper  string
	AdapterTSLanguage string
	VendorConfig      string
}

func Load() (*Settings, error) {
	return LoadFrom(environment())
}

func environment() map[string]string {
	values := make(map[string]string)
	for _, entry := range os.Environ() {
		key, value, ok := strings.Cut(entry, "=")
		if ok {
			values[key] = value
		}
	}
	return values
}

func LoadFrom(env map[string]string) (*Settings, error) {
	password := strings.TrimSpace(env["AMD_PASSWORD"])
	if password == "" {
		return nil, fmt.Errorf("AMD_PASSWORD is unset or empty. The hub has one shared password and no default; set it in the environment")
	}
	libraryRoots, err := requiredPaths(env, "AMD_LIBRARY_ROOTS", "/library")
	if err != nil {
		return nil, err
	}
	port, err := portValue(env, "AMD_PORT", DefaultPort)
	if err != nil {
		return nil, err
	}
	ripConcurrency, err := concurrency(env)
	if err != nil {
		return nil, err
	}
	wrapperPort, err := portValue(env, "AMD_WRAPPER_PORT", DefaultWrapperPort)
	if err != nil {
		return nil, err
	}
	lanes, err := laneCount(env)
	if err != nil {
		return nil, err
	}
	scope, err := artistScope(env)
	if err != nil {
		return nil, err
	}
	secret, err := sessionSecret(env)
	if err != nil {
		return nil, err
	}
	codecFallback, err := flag(env, "AMD_CODEC_FALLBACK", true)
	if err != nil {
		return nil, err
	}
	vendorConfig := text(env, "AMD_VENDOR_CONFIG", DefaultVendorConfig)
	if !filepath.IsAbs(vendorConfig) {
		vendorConfig, err = filepath.Abs(vendorConfig)
		if err != nil {
			return nil, fmt.Errorf("AMD_VENDOR_CONFIG cannot be made absolute: %w", err)
		}
	}
	m3u8, err := m3u8Count(env)
	if err != nil {
		return nil, err
	}
	adapterMode := text(env, "AMD_ADAPTER_MODE", DefaultAdapterMode)
	if adapterMode != "python" && adapterMode != "amcore-ts" {
		return nil, fmt.Errorf("AMD_ADAPTER_MODE must be python or amcore-ts, got %q", adapterMode)
	}
	if adapterMode == "amcore-ts" && lanes != 1 {
		return nil, fmt.Errorf("AMD_WRAPPER_LANES must be 1 when AMD_ADAPTER_MODE=amcore-ts, got %d: the TypeScript shim does not implement separate device lanes", lanes)
	}

	wrapperHost := text(env, "AMD_WRAPPER_HOST", DefaultWrapperHost)
	if !loopbackHost(wrapperHost) {
		return nil, fmt.Errorf("AMD_WRAPPER_HOST must be a loopback address (127.0.0.1, ::1 or localhost), got %q: the wrapper API is unauthenticated and must never be reachable off the container loopback", wrapperHost)
	}

	return &Settings{
		Password:          password,
		Bind:              text(env, "AMD_BIND", DefaultBind),
		Port:              port,
		LibraryRoots:      libraryRoots,
		RipConcurrency:    ripConcurrency,
		WrapperBinary:     text(env, "AMD_WRAPPER_BINARY", DefaultWrapperBinary),
		WrapperBaseDir:    text(env, "AMD_WRAPPER_BASE_DIR", DefaultWrapperBaseDir),
		WrapperHost:       wrapperHost,
		WrapperPort:       wrapperPort,
		WrapperLanes:      lanes,
		DedupArtistScope:  scope,
		DBPath:            text(env, "AMD_DB_PATH", DefaultDBPath),
		SessionSecret:     secret,
		NotifyWebhookURL:  text(env, "AMD_NOTIFY_WEBHOOK_URL", ""),
		CodecFallback:     codecFallback,
		AdapterSocket:     text(env, "AMD_ADAPTER_SOCKET", DefaultAdapterSocket),
		AdapterPython:     text(env, "AMD_ADAPTER_PYTHON", DefaultAdapterPython),
		AdapterMode:       adapterMode,
		AdapterNode:       text(env, "AMD_ADAPTER_NODE", DefaultAdapterNode),
		AdapterTSEntry:    text(env, "AMD_ADAPTER_TS_ENTRY", DefaultAdapterTSEntry),
		AdapterTSRoot:     text(env, "AMD_TS_DOWNLOAD_ROOT", libraryRoots[0]),
		AdapterTSWrapper:  text(env, "AMD_TS_WRAPPER_BINARY", DefaultAdapterTSWrapper),
		AdapterTSLanguage: text(env, "AMD_TS_LANGUAGE", DefaultAdapterTSLanguage),
		VendorConfig:      vendorConfig,
		M3U8Concurrency:   m3u8,
	}, nil
}

func loopbackHost(raw string) bool {
	host := strings.ToLower(strings.TrimSpace(raw))
	if host == "localhost" {
		return true
	}
	host = strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func text(env map[string]string, key, fallback string) string {
	value := strings.TrimSpace(env[key])
	if value == "" {
		return fallback
	}
	return value
}

func flag(env map[string]string, key string, fallback bool) (bool, error) {
	raw, ok := env[key]
	if !ok || strings.TrimSpace(raw) == "" {
		return fallback, nil
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	default:
		return false, fmt.Errorf("%s must be one of 1/0, true/false, yes/no or on/off, got %q", key, raw)
	}
}

func portValue(env map[string]string, key string, fallback int) (int, error) {
	raw := text(env, key, "")
	if raw == "" {
		return fallback, nil
	}
	value, err := pythonInt(raw)
	if err != nil {
		return 0, fmt.Errorf("%s must be an integer, got %q", key, raw)
	}
	if value < MinPort || value > MaxPort {
		return 0, fmt.Errorf("%s must be between %d and %d, got %d", key, MinPort, MaxPort, value)
	}
	return value, nil
}

func paths(env map[string]string, key string) []string {
	raw := text(env, key, "")
	if raw == "" {
		return nil
	}
	var roots []string
	for _, part := range strings.Split(raw, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			roots = append(roots, trimmed)
		}
	}
	return roots
}

func requiredPaths(env map[string]string, key, example string) ([]string, error) {
	raw := text(env, key, "")
	if raw == "" {
		return nil, fmt.Errorf("%s is unset. Name every container-side directory that holds your music library, comma-separated, e.g. %s=%s", key, key, example)
	}
	roots := paths(env, key)
	if len(roots) == 0 {
		return nil, fmt.Errorf("%s is set but contains no usable path", key)
	}
	return roots, nil
}

func artistScope(env map[string]string) (string, error) {
	value := text(env, "AMD_DEDUP_ARTIST_SCOPE", "loose")
	if value == "loose" || value == "strict" {
		return value, nil
	}
	return "", fmt.Errorf("AMD_DEDUP_ARTIST_SCOPE must be 'loose' or 'strict', got %q", value)
}

func laneCount(env map[string]string) (int, error) {
	raw := text(env, "AMD_WRAPPER_LANES", "")
	if raw == "" {
		return DefaultWrapperLanes, nil
	}
	count, err := pythonInt(raw)
	if err != nil {
		return 0, fmt.Errorf("AMD_WRAPPER_LANES must be a whole number, got %q", raw)
	}
	if count < 1 {
		return 0, fmt.Errorf("AMD_WRAPPER_LANES must be at least 1, got %d", count)
	}
	if count > MaxWrapperLanes {
		return 0, fmt.Errorf("AMD_WRAPPER_LANES=%d is above the ceiling of %d: each lane presents itself to Apple as a separate device", count, MaxWrapperLanes)
	}
	return count, nil
}

func concurrency(env map[string]string) (int, error) {
	raw := text(env, "AMD_RIP_CONCURRENCY", "")
	if raw == "" {
		return DefaultRipConcurrency, nil
	}
	count, err := pythonInt(raw)
	if err != nil {
		return 0, fmt.Errorf("AMD_RIP_CONCURRENCY must be a whole number, got %q", raw)
	}
	if count < 1 {
		return 0, fmt.Errorf("AMD_RIP_CONCURRENCY must be at least 1, got %d", count)
	}
	return count, nil
}

func m3u8Count(env map[string]string) (int, error) {
	raw := text(env, "AMD_M3U8_CONCURRENCY", "")
	if raw == "" {
		return 0, nil
	}
	value, err := pythonInt(raw)
	if err != nil {
		return 0, fmt.Errorf("AMD_M3U8_CONCURRENCY must be an integer, got %q", raw)
	}
	if value != 0 && (value < 1 || value > 16) {
		return 0, fmt.Errorf("AMD_M3U8_CONCURRENCY must be between 1 and 16, or 0 for auto, got %d", value)
	}
	return value, nil
}

// pythonInt accepts the decimal spellings Python int(str) accepts: Unicode
// decimal digits, surrounding Python whitespace, a sign, and single underscores
// between digits. strconv does not accept any of those even though the Python
// configuration loader does.
func pythonInt(raw string) (int, error) {
	trimmed := strings.TrimFunc(raw, isPythonWhitespace)
	if trimmed == "" {
		return 0, fmt.Errorf("empty integer")
	}
	sign := 1
	if trimmed[0] == '+' || trimmed[0] == '-' {
		if trimmed[0] == '-' {
			sign = -1
		}
		trimmed = trimmed[1:]
	}
	if trimmed == "" {
		return 0, fmt.Errorf("sign without digits")
	}

	parts := strings.Split(trimmed, "_")
	value := 0
	for _, part := range parts {
		if part == "" {
			return 0, fmt.Errorf("underscore must separate digits")
		}
		for _, char := range part {
			digit, ok := decimalDigitValue(char)
			if !ok {
				return 0, fmt.Errorf("non-decimal character %q", char)
			}
			if value > (math.MaxInt-digit)/10 {
				return 0, fmt.Errorf("integer overflows int")
			}
			value = value*10 + digit
		}
	}
	return sign * value, nil
}

func decimalDigitValue(char rune) (int, bool) {
	for _, digitRange := range unicode.Nd.R16 {
		lo := rune(digitRange.Lo)
		if char < lo {
			break
		}
		if char <= rune(digitRange.Hi) {
			return int(char-lo) % 10, true
		}
	}
	for _, digitRange := range unicode.Nd.R32 {
		lo := rune(digitRange.Lo)
		if char < lo {
			break
		}
		if char <= rune(digitRange.Hi) {
			return int(char-lo) % 10, true
		}
	}
	return 0, false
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

func sessionSecret(env map[string]string) ([]byte, error) {
	raw := strings.TrimSpace(env["AMD_SESSION_SECRET"])
	if raw == "" {
		secret := make([]byte, MinSessionSecretChars)
		if _, err := rand.Read(secret); err != nil {
			return nil, fmt.Errorf("generate AMD_SESSION_SECRET: %w", err)
		}
		return secret, nil
	}
	chars := utf8.RuneCountInString(raw)
	if chars < MinSessionSecretChars {
		return nil, fmt.Errorf("AMD_SESSION_SECRET must be at least %d characters, got %d", MinSessionSecretChars, chars)
	}
	distinct := make(map[rune]struct{})
	for _, char := range raw {
		distinct[char] = struct{}{}
	}
	if len(distinct) < MinSecretDistinctChar {
		return nil, fmt.Errorf("AMD_SESSION_SECRET must use at least %d distinct characters, got %d", MinSecretDistinctChar, len(distinct))
	}
	return []byte(raw), nil
}
