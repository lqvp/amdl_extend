package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lqvp/amdl_extend/internal/auth"
	"github.com/lqvp/amdl_extend/internal/config"
	"github.com/lqvp/amdl_extend/internal/jobs"
)

func newJobServer(t *testing.T) (*Server, *jobs.Store, *http.Cookie) {
	t.Helper()
	store, err := jobs.Open(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	settings := &config.Settings{Password: "correct horse", SessionSecret: []byte("01234567890123456789012345678901")}
	sessions, err := auth.NewStore(settings.SessionSecret)
	if err != nil {
		t.Fatal(err)
	}
	server := New(settings, sessions, store)
	cookie := auth.Cookie(sessions.Issue(), false)
	return server, store, cookie
}

func authed(request *http.Request, cookie *http.Cookie) *http.Request {
	request.AddCookie(cookie)
	return request
}

func seedJob(t *testing.T, store *jobs.Store) int64 {
	t.Helper()
	result, err := store.CreateBatch("https://music.apple.com/jp/album/x/1", "album", []jobs.Leaf{{AdamID: "a1", Title: "song", Codec: "alac", Language: "ja"}}, false)
	if err != nil || len(result.Created) != 1 {
		t.Fatalf("result=%#v err=%v", result, err)
	}
	return result.Created[0]
}

func TestJobWindowCountsAndGet(t *testing.T) {
	server, store, cookie := newJobServer(t)
	id := seedJob(t, store)
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, authed(httptest.NewRequest("GET", "/api/jobs", nil), cookie))
	if recorder.Code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	var window map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &window); err != nil {
		t.Fatal(err)
	}
	rows := window["jobs"].([]any)
	if len(rows) != 1 {
		t.Fatalf("rows=%v", rows)
	}
	row := rows[0].(map[string]any)
	if row["id"].(float64) != float64(id) || row["url_type"] != "album" || row["force"] != false {
		t.Fatalf("row=%#v", row)
	}
	if _, missing := row["estimated_bytes"]; !missing {
		t.Fatal("estimated_bytes missing")
	}

}

func TestJobRetryCancelAndDeleteGuards(t *testing.T) {
	server, store, cookie := newJobServer(t)
	id := seedJob(t, store)
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, authed(httptest.NewRequest("POST", "/api/jobs/"+intString(id)+"/retry", nil), cookie))
	if recorder.Code != http.StatusConflict {
		t.Fatalf("active retry=%d", recorder.Code)
	}

	recorder = httptest.NewRecorder()
	server.ServeHTTP(recorder, authed(httptest.NewRequest("DELETE", "/api/jobs/"+intString(id), nil), cookie))
	if recorder.Code != http.StatusOK {
		t.Fatalf("delete=%d body=%s", recorder.Code, recorder.Body.String())
	}
	var row map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &row); err != nil || row["status"] != "cancelled" {
		t.Fatalf("row=%v err=%v", row, err)
	}

	recorder = httptest.NewRecorder()
	server.ServeHTTP(recorder, authed(httptest.NewRequest("POST", "/api/jobs/"+intString(id)+"/retry", nil), cookie))
	if recorder.Code != http.StatusOK {
		t.Fatalf("terminal retry=%d body=%s", recorder.Code, recorder.Body.String())
	}

	recorder = httptest.NewRecorder()
	server.ServeHTTP(recorder, authed(httptest.NewRequest("DELETE", "/api/jobs/pending", nil), cookie))
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), `"deleted":1`) {
		t.Fatalf("bulk=%d %s", recorder.Code, recorder.Body.String())
	}
}

func intString(id int64) string { return fmt.Sprintf("%d", id) }

func TestJobExportCSVAndValidation(t *testing.T) {
	server, store, cookie := newJobServer(t)
	seedJob(t, store)
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, authed(httptest.NewRequest("GET", "/api/jobs/export?kind=queue&format=csv", nil), cookie))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	if !strings.HasPrefix(recorder.Body.String(), "\ufeffid,url,url_type") {
		t.Fatalf("csv prefix=%q", recorder.Body.String()[:40])
	}
	if !strings.Contains(recorder.Body.String(), "https://music.apple.com/jp/album/x/1") {
		t.Fatalf("csv=%q", recorder.Body.String())
	}
	if !strings.HasPrefix(recorder.Header().Get("Content-Disposition"), "attachment; filename=\"amd-hub-queue-") {
		t.Fatalf("disposition=%q", recorder.Header().Get("Content-Disposition"))
	}

	recorder = httptest.NewRecorder()
	server.ServeHTTP(recorder, authed(httptest.NewRequest("GET", "/api/jobs/export?kind=bad", nil), cookie))
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("bad kind=%d", recorder.Code)
	}
	for _, target := range []string{"/api/jobs/export?kind=", "/api/jobs/export?format="} {
		recorder = httptest.NewRecorder()
		server.ServeHTTP(recorder, authed(httptest.NewRequest("GET", target, nil), cookie))
		if recorder.Code != http.StatusBadRequest {
			t.Fatalf("%s=%d", target, recorder.Code)
		}
	}
}

type fakeCatalog struct{}

func (fakeCatalog) Catalog(ctx context.Context, method string, payload any) (json.RawMessage, error) {
	if method != "song-info" {
		return nil, fmt.Errorf("unexpected method %s", method)
	}
	return json.Marshal(map[string]any{"data": []any{map[string]any{"id": payload.(map[string]any)["song_id"], "type": "songs", "attributes": map[string]any{"name": "Song", "albumName": "Album", "artistName": "Artist", "durationInMillis": 1000, "url": "https://music.apple.com/jp/song/song/123"}}}})
}
func (fakeCatalog) RealURL(ctx context.Context, raw string) (string, error) { return raw, nil }

func newCreateServer(t *testing.T) (*Server, *jobs.Store, *http.Cookie) {
	server, store, cookie := newJobServer(t)
	server.deps.Catalog = fakeCatalog{}
	server.deps.DefaultLanguage = func() string { return "ja" }
	return server, store, cookie
}

func postJobs(t *testing.T, server *Server, cookie *http.Cookie, body string) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest("POST", "/api/jobs", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	server.ServeHTTP(recorder, authed(request, cookie))
	return recorder
}

func TestCreateJobsQueuesValidURLsAndKeepsFailuresIsolated(t *testing.T) {
	server, _, cookie := newCreateServer(t)
	response := postJobs(t, server, cookie, `{"urls":["https://music.apple.com/jp/song/song/123","not a url"],"codec":"alac"}`)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body["created"].([]any)) != 1 || len(body["problems"].([]any)) != 1 {
		t.Fatalf("body=%#v", body)
	}

	response = postJobs(t, server, cookie, `{"urls":["not a url"],"codec":"alac"}`)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("all rejected status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestCreateJobsTooLargeBodyIsRequestEntityTooLarge(t *testing.T) {
	server, _, cookie := newCreateServer(t)
	body := `{"urls":["` + strings.Repeat("a", 128*1024) + `"],"codec":"alac"}`
	response := postJobs(t, server, cookie, body)
	if response.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if !strings.Contains(response.Body.String(), "too large") {
		t.Fatalf("body=%s", response.Body.String())
	}
}

func TestCreateJobsDeduplicatesAndValidatesInput(t *testing.T) {
	server, _, cookie := newCreateServer(t)
	valid := `{"urls":["https://music.apple.com/jp/song/song/123"],"codec":"alac"}`
	if response := postJobs(t, server, cookie, valid); response.Code != http.StatusOK {
		t.Fatalf("first=%d %s", response.Code, response.Body.String())
	}
	response := postJobs(t, server, cookie, valid)
	if response.Code != http.StatusOK {
		t.Fatalf("second=%d %s", response.Code, response.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body["deduplicated"].([]any)) != 1 || len(body["created"].([]any)) != 0 {
		t.Fatalf("body=%#v", body)
	}

	for _, postBody := range []string{`{"urls":[],"codec":"alac"}`, `{"urls":["https://music.apple.com/jp/song/song/123"],"codec":"bad"}`} {
		if response := postJobs(t, server, cookie, postBody); response.Code != http.StatusBadRequest {
			t.Fatalf("%s => %d", postBody, response.Code)
		}
	}
}

func TestCreateJobsPrescanSkipsLibraryDuplicates(t *testing.T) {
	server, store, cookie := newCreateServer(t)
	server.deps.PrescanDuplicate = func(ctx context.Context, leaf jobs.Leaf) (string, bool) {
		return "duplicate:/library/album/song.m4a", true
	}
	response := postJobs(t, server, cookie, `{"urls":["https://music.apple.com/jp/song/song/123"],"codec":"alac"}`)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body["created"].([]any)) != 0 || len(body["skipped"].([]any)) != 1 {
		t.Fatalf("body=%#v", body)
	}
	job, err := store.Get(int64(body["skipped"].([]any)[0].(float64)))
	if err != nil || job == nil {
		t.Fatalf("job=%v err=%v", job, err)
	}
	if job.Status != "skipped" || job.SkipReason == nil || *job.SkipReason != "duplicate:/library/album/song.m4a" {
		t.Fatalf("job=%#v", job)
	}
	if job.FinishedAt == nil {
		t.Fatalf("skipped row has no finished_at: %#v", job)
	}
}

func TestCreateJobsPrescanForceBypassesAndErrorCreatesQueued(t *testing.T) {
	server, store, cookie := newCreateServer(t)
	calls := 0
	server.deps.PrescanDuplicate = func(ctx context.Context, leaf jobs.Leaf) (string, bool) {
		calls++
		return "", false
	}
	response := postJobs(t, server, cookie, `{"urls":["https://music.apple.com/jp/song/song/123"],"codec":"alac","force":true}`)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if calls != 0 {
		t.Fatalf("force still prescanned %d times", calls)
	}
	var body map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	job, err := store.Get(int64(body["created"].([]any)[0].(float64)))
	if err != nil || job == nil || job.Status != "queued" {
		t.Fatalf("job=%#v err=%v", job, err)
	}
}
