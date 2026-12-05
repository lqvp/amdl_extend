package vendorclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCatalogAndAPIError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/catalog/song-info" {
			var payload map[string]any
			_ = json.NewDecoder(r.Body).Decode(&payload)
			if payload["song_id"] != "s1" || payload["storefront"] != "jp" {
				t.Errorf("payload=%v", payload)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"id": "s1"}}})
			return
		}
		w.WriteHeader(409)
		_ = json.NewEncoder(w).Encode(map[string]any{"detail": "duplicate active adam_id"})
	}))
	defer server.Close()
	client := New(server.URL, server.Client())
	raw, err := client.Catalog(context.Background(), "song-info", map[string]any{"song_id": "s1", "storefront": "jp", "lang": "ja"})
	if err != nil || !strings.Contains(string(raw), "s1") {
		t.Fatalf("raw=%s err=%v", raw, err)
	}
	_, err = client.Catalog(context.Background(), "missing", map[string]any{})
	apiErr, ok := err.(APIError)
	if !ok || apiErr.StatusCode != 409 || !strings.Contains(apiErr.Detail, "duplicate") {
		t.Fatalf("err=%v", err)
	}
}

func TestEventsDecodesNDJSON(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = w.Write([]byte("{\"type\":\"progress\",\"rip_id\":\"r1\",\"adam_id\":\"a1\",\"bytes_done\":1,\"bytes_total\":2,\"fraction\":0.5}\n"))
		_, _ = w.Write([]byte("{\"type\":\"terminal\",\"rip_id\":\"r1\",\"adam_id\":\"a1\",\"status\":\"done\"}\n"))
	}))
	defer server.Close()
	client := New(server.URL, server.Client())
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	events, errs, err := client.Events(ctx, "r1")
	if err != nil {
		t.Fatal(err)
	}
	first := <-events
	second := <-events
	if first.Type != "progress" || first.BytesDone != 1 || !first.HasBytesTotal() || !first.HasFraction() || second.Type != "terminal" || second.Status != "done" {
		t.Fatalf("events=%#v %#v", first, second)
	}
	if err := <-errs; err != nil {
		t.Fatal(err)
	}
}

func TestEventsPreservesUnknownProgressAsSentinels(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("{\"type\":\"progress\",\"rip_id\":\"r1\",\"adam_id\":\"a1\",\"bytes_done\":1,\"bytes_total\":null,\"fraction\":null}\n"))
		_, _ = w.Write([]byte("{\"type\":\"terminal\",\"rip_id\":\"r1\",\"adam_id\":\"a1\",\"status\":\"done\"}\n"))
	}))
	defer server.Close()
	client := New(server.URL, server.Client())
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	events, _, err := client.Events(ctx, "r1")
	if err != nil {
		t.Fatal(err)
	}
	first := <-events
	if first.HasBytesTotal() || first.HasFraction() {
		t.Fatalf("unknown progress became zero: %#v", first)
	}
}
