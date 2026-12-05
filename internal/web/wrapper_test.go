package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/lqvp/amdl_extend/internal/wrappers"
)

func wrapperTestServer(t *testing.T) (*Server, *http.Cookie) {
	t.Helper()
	server, _, cookie := newJobServer(t)
	server.settings.LibraryRoots = []string{t.TempDir()}
	server.settings.DedupArtistScope = "loose"
	specs := []wrappers.LaneSpec{{Index: 0, BaseDir: t.TempDir(), Port: 19001}, {Index: 1, BaseDir: t.TempDir(), Port: 19002}}
	server.deps.WrapperPool = wrappers.NewPool(specs, filepath.Join(t.TempDir(), "missing-wrapper"), "127.0.0.1", nil, 19000, nil)
	server.deps.WrapperState = NewWrapperRuntimeState()
	server.deps.PoolStatus = func() (int, int) { return 2, 4 }
	return server, cookie
}

func wrapperRequest(t *testing.T, server *Server, cookie *http.Cookie, method, path string) (int, map[string]any) {
	t.Helper()
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, authed(httptest.NewRequest(method, path, nil), cookie))
	var body map[string]any
	if recorder.Body.Len() != 0 {
		if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s %s invalid json %q: %v", method, path, recorder.Body.String(), err)
		}
	}
	return recorder.Code, body
}

func TestWrapperStatusAndLanesUseSharedVocabulary(t *testing.T) {
	server, cookie := wrapperTestServer(t)
	status, body := wrapperRequest(t, server, cookie, "GET", "/api/status")
	if status != http.StatusOK {
		t.Fatalf("status=%d body=%#v", status, body)
	}
	wrapper := body["wrapper"].(map[string]any)
	if wrapper["running"] != false || wrapper["problem"] != "unavailable" || wrapper["regions"] == nil {
		t.Fatalf("wrapper=%#v", wrapper)
	}
	if body["queue_paused"] != false || body["library"].(map[string]any)["scanning"] != true {
		t.Fatalf("body=%#v", body)
	}

	status, body = wrapperRequest(t, server, cookie, "GET", "/api/wrapper/lanes")
	if status != http.StatusOK || len(body["lanes"].([]any)) != 2 || body["ripping"].(float64) != 2 {
		t.Fatalf("lanes status=%d body=%#v", status, body)
	}
	lane := body["lanes"].([]any)[1].(map[string]any)
	if lane["id"] != "lane1" || lane["index"].(float64) != 1 || lane["problem"] != "unavailable" {
		t.Fatalf("lane=%#v", lane)
	}
}

func TestWrapperLaneRejectsUnknownOrMissingLane(t *testing.T) {
	server, cookie := wrapperTestServer(t)
	status, body := wrapperRequest(t, server, cookie, "POST", "/api/wrapper/lanes/9/start")
	if status != http.StatusNotFound || body["problem"] != "no-such-lane" {
		t.Fatalf("status=%d body=%#v", status, body)
	}
	status, _ = wrapperRequest(t, server, cookie, "POST", "/api/wrapper/lanes/0/nonsense")
	if status != http.StatusNotFound {
		t.Fatalf("status=%d", status)
	}
}

func TestWrapperEndpointsRequireAuth(t *testing.T) {
	server, _ := wrapperTestServer(t)
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, httptest.NewRequest("GET", "/api/status", nil))
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status=%d", recorder.Code)
	}
}
