package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/lqvp/amdl_extend/internal/events"
)

func streamingServer(t *testing.T) (*Server, *httptest.Server, *http.Cookie) {
	t.Helper()
	server, store, cookie := newJobServer(t)
	server.deps.Events = events.NewBroker(8)
	server.deps.RecentLog = events.NewRecentLog(8)
	seedJob(t, store)
	httpServer := httptest.NewServer(server)
	t.Cleanup(httpServer.Close)
	return server, httpServer, cookie
}

func dialJobsWS(t *testing.T, httpServer *httptest.Server, cookie *http.Cookie, extra http.Header) *websocket.Conn {
	t.Helper()
	header := http.Header{}
	if cookie != nil {
		header.Set("Cookie", cookie.String())
	}
	for key, values := range extra {
		for _, value := range values {
			header.Set(key, value)
		}
	}
	target := "ws" + strings.TrimPrefix(httpServer.URL, "http") + "/api/jobs/ws"
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	connection, _, err := websocket.Dial(ctx, target, &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = connection.Close(websocket.StatusNormalClosure, "test done") })
	return connection
}

func readWSJSON(t *testing.T, connection *websocket.Conn) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	messageType, data, err := connection.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if messageType != websocket.MessageText {
		t.Fatalf("type=%v", messageType)
	}
	var frame map[string]any
	if err := json.Unmarshal(data, &frame); err != nil {
		t.Fatalf("frame=%s err=%v", data, err)
	}
	return frame
}

func TestJobsWebSocketSnapshotAndLiveFrame(t *testing.T) {
	server, httpServer, cookie := streamingServer(t)
	connection := dialJobsWS(t, httpServer, cookie, nil)
	frame := readWSJSON(t, connection)
	if frame["kind"] != "snapshot" || frame["queue_paused"] != false {
		t.Fatalf("snapshot=%#v", frame)
	}
	for _, key := range []string{"jobs", "history_has_more", "history_before_id", "counts", "log"} {
		if _, ok := frame[key]; !ok {
			t.Fatalf("snapshot lacks %s: %#v", key, frame)
		}
	}
	jobs := frame["jobs"].([]any)
	if len(jobs) != 1 {
		t.Fatalf("jobs=%v", jobs)
	}
	if err := server.deps.Events.Publish("jobs", map[string]any{"kind": "log", "line": "hello", "seq": 1}); err != nil {
		t.Fatal(err)
	}
	frame = readWSJSON(t, connection)
	if frame["kind"] != "log" || frame["line"] != "hello" || frame["seq"].(float64) != 1 {
		t.Fatalf("live=%#v", frame)
	}
}

func TestJobsWebSocketCloseCodes(t *testing.T) {
	t.Run("unauthenticated", func(t *testing.T) {
		_, httpServer, _ := streamingServer(t)
		connection := dialJobsWS(t, httpServer, nil, nil)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, _, err := connection.Read(ctx)
		if websocket.CloseStatus(err) != 4401 {
			t.Fatalf("status=%d err=%v", websocket.CloseStatus(err), err)
		}
	})
	t.Run("cross origin", func(t *testing.T) {
		_, httpServer, cookie := streamingServer(t)
		connection := dialJobsWS(t, httpServer, cookie, http.Header{"Origin": {"https://evil.example"}})
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, _, err := connection.Read(ctx)
		if websocket.CloseStatus(err) != 4403 {
			t.Fatalf("status=%d err=%v", websocket.CloseStatus(err), err)
		}
	})
}

func TestJobsWebSocketExpiredSessionDoesNotWriteAnotherEvent(t *testing.T) {
	server, httpServer, cookie := streamingServer(t)
	connection := dialJobsWS(t, httpServer, cookie, nil)
	if frame := readWSJSON(t, connection); frame["kind"] != "snapshot" {
		t.Fatalf("frame=%#v", frame)
	}
	server.sessions.Retire()
	if err := server.deps.Events.Publish("jobs", map[string]any{"kind": "log", "line": "must not leak", "seq": 1}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, data, err := connection.Read(ctx)
	if websocket.CloseStatus(err) != 4401 {
		t.Fatalf("status=%d data=%s err=%v", websocket.CloseStatus(err), data, err)
	}
	if strings.Contains(string(data), "must not leak") {
		t.Fatal("event was written after the session expired")
	}
}
