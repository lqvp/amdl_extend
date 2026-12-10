package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDownloadRootFromFormat(t *testing.T) {
	tests := map[string]string{
		"/library/{artist}/{album}": "/library",
		"/library/music":            "/library/music",
		"/library/music/{album}":    "/library/music",
	}
	for value, want := range tests {
		got, err := DownloadRootFromFormat(value)
		if err != nil || got != want {
			t.Fatalf("DownloadRootFromFormat(%q)=%q,%v; want %q", value, got, err, want)
		}
	}
	for _, value := range []string{"library/{artist}/{album}", "/library/{artist}/../outside"} {
		if _, err := DownloadRootFromFormat(value); err == nil {
			t.Fatalf("DownloadRootFromFormat(%q) unexpectedly succeeded", value)
		}
	}
}

func writeVendorConfig(t *testing.T, value string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("[download]\ndirPathFormat = \""+value+"\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestValidateDownloadRoot(t *testing.T) {
	config := writeVendorConfig(t, "/library/{artist}/{album}")
	if err := ValidateDownloadRoot(config, []string{"/archive", "/library"}); err != nil {
		t.Fatal(err)
	}

	config = writeVendorConfig(t, "/elsewhere/{artist}/{album}")
	err := ValidateDownloadRoot(config, []string{"/library"})
	if err == nil || !strings.Contains(err.Error(), "/elsewhere/{artist}/{album}") || !strings.Contains(err.Error(), "/library") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidateDownloadRootDoesNotResolveSymlinks(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.MkdirAll(filepath.Join(real, "music"), 0o755); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(real, alias); err != nil {
		t.Fatal(err)
	}
	config := writeVendorConfig(t, alias+"/music/{album}")
	if err := ValidateDownloadRoot(config, []string{filepath.Join(real, "music")}); err == nil || !strings.Contains(err.Error(), "alias") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidateStaticDownloadRoot(t *testing.T) {
	if err := ValidateStaticDownloadRoot("/library/music", []string{"/library"}); err != nil {
		t.Fatal(err)
	}
	if err := ValidateStaticDownloadRoot("relative", []string{"/library"}); err == nil {
		t.Fatal("relative adapter root accepted")
	}
	if err := ValidateStaticDownloadRoot("/elsewhere", []string{"/library"}); err == nil {
		t.Fatal("outside adapter root accepted")
	}
}
