package config

import (
	"strings"
	"testing"
)

func TestValidateStaticDownloadRoot(t *testing.T) {
	if err := ValidateStaticDownloadRoot("/library", []string{"/archive", "/library"}); err != nil {
		t.Fatal(err)
	}
	if err := ValidateStaticDownloadRoot("/library/music-videos", []string{"/library"}); err != nil {
		t.Fatal(err)
	}
	err := ValidateStaticDownloadRoot("/elsewhere", []string{"/library"})
	if err == nil || !strings.Contains(err.Error(), "outside") {
		t.Fatalf("outside root error = %v", err)
	}
	if err := ValidateStaticDownloadRoot("relative", []string{"/library"}); err == nil {
		t.Fatal("relative root accepted")
	}
}
