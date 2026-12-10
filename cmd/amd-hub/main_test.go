package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/lqvp/amdl_extend/internal/auth"
	"github.com/lqvp/amdl_extend/internal/config"
	"github.com/lqvp/amdl_extend/internal/jobs"
	"github.com/lqvp/amdl_extend/internal/library"
	"github.com/lqvp/amdl_extend/internal/vendorclient"
	"github.com/lqvp/amdl_extend/internal/web"
)

func TestHealthEndpoint(t *testing.T) {
	settings := &config.Settings{Password: "password", SessionSecret: []byte("01234567890123456789012345678901")}
	sessions, err := auth.NewStore(settings.SessionSecret)
	if err != nil {
		t.Fatal(err)
	}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	web.New(settings, sessions, nil).ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d", recorder.Code)
	}
	var body map[string]string
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["status"] != "ok" {
		t.Fatalf("body = %#v", body)
	}
}

func TestCheckDuplicateUsesTheRenderedOutputFilename(t *testing.T) {
	root := t.TempDir()
	albumDir := filepath.Join(root, "Artist", "Album")
	if err := os.MkdirAll(albumDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(albumDir, "1-01 1 a.m. (feat. X).m4a"), []byte("audio"), 0o644); err != nil {
		t.Fatal(err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/v1/render-song-filename" {
			http.NotFound(writer, request)
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"filename":"1-01 1 a.m. (feat. X).m4a"}`))
	}))
	defer server.Close()

	leaf := jobs.Leaf{
		AdamID: "1", Title: "1 a.m. (feat. X)", AlbumName: "Album", ArtistName: "Artist",
		Codec: "alac", Language: "ja", URL: "https://music.apple.com/jp/song/x/1", Storefront: "jp",
	}
	reason, duplicate, err := checkDuplicate(
		context.Background(), library.NewScanCache([]string{root}), vendorclient.New(server.URL, server.Client()), leaf, "loose",
	)
	if err != nil {
		t.Fatal(err)
	}
	if !duplicate {
		t.Fatal("rendered output filename did not match the existing library file")
	}
	if reason == "" {
		t.Fatal("duplicate without evidence paths")
	}
}

func TestAmcoreTSModeSelectsTheNodeAdapterAndWrapperShim(t *testing.T) {
	settings := &config.Settings{
		AdapterMode: "amcore-ts", AdapterPython: "/python", AdapterNode: "/node",
		AdapterTSEntry: "/adapter/server.js", WrapperBinary: "/old-wrapper", AdapterTSWrapper: "/adapter/wrapper.js",
	}
	command := adapterCommandFor(settings)
	if len(command) != 2 || command[0] != "/node" || command[1] != "/adapter/server.js" {
		t.Fatalf("adapter command = %#v", command)
	}
	if got := wrapperBinaryFor(settings); got != "/adapter/wrapper.js" {
		t.Fatalf("wrapper binary = %q", got)
	}
}

func TestPythonModeKeepsTheSupportedAdapterAndWrapper(t *testing.T) {
	settings := &config.Settings{
		AdapterMode: "python", AdapterPython: "/python", AdapterNode: "/node",
		AdapterTSEntry: "/adapter/server.js", WrapperBinary: "/old-wrapper", AdapterTSWrapper: "/adapter/wrapper.js",
	}
	command := adapterCommandFor(settings)
	if len(command) != 3 || command[0] != "/python" || command[2] != "vendor_adapter.app" {
		t.Fatalf("adapter command = %#v", command)
	}
	if got := wrapperBinaryFor(settings); got != "/old-wrapper" {
		t.Fatalf("wrapper binary = %q", got)
	}
}
