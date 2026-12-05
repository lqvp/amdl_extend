package wrappers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func laneServer(t *testing.T, handler http.HandlerFunc) (int, func()) {
	t.Helper()
	server := httptest.NewServer(handler)
	var port int
	_, err := fmt.Sscanf(server.Listener.Addr().String(), "127.0.0.1:%d", &port)
	if err != nil {
		t.Fatal(err)
	}
	return port, server.Close
}

func successEnvelope() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0,"msg":"SUCCESS","data":{"ok":true}}`))
	}
}

func TestLaneRouterAffinityAndFailureMove(t *testing.T) {
	var mu sync.Mutex
	firstHits, secondHits := 0, 0

	// The counting closures do not know their port until the listener exists, so count by URL path in a simpler second fixture.
	first, closeFirst := laneServer(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		firstHits++
		mu.Unlock()
		successEnvelope()(w, r)
	})
	defer closeFirst()
	second, closeSecond := laneServer(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		secondHits++
		mu.Unlock()
		successEnvelope()(w, r)
	})
	defer closeSecond()
	router := NewLaneRouter([]int{first, second}, "127.0.0.1", time.Second)
	params := url.Values{"adamId": {"track"}}
	for range 4 {
		result, err := router.Forward(context.Background(), http.MethodGet, "/m3u8", params, nil, "track", nil, "")
		if err != nil {
			t.Fatal(err)
		}
		if result.StatusCode != 200 {
			t.Fatalf("status = %d", result.StatusCode)
		}
	}
	if (firstHits == 4) == (secondHits == 4) {
		t.Fatalf("affinity split across lanes: first=%d second=%d", firstHits, secondHits)
	}
}

func TestLaneRouterRetriesServerFailureOnSibling(t *testing.T) {
	first, closeFirst := laneServer(t, func(w http.ResponseWriter, r *http.Request) { http.Error(w, "bad", 503) })
	defer closeFirst()
	second, closeSecond := laneServer(t, successEnvelope())
	defer closeSecond()
	router := NewLaneRouter([]int{first, second}, "127.0.0.1", time.Second)
	router.Remember("track", first, time.Now())
	result, err := router.Forward(context.Background(), http.MethodGet, "/key", url.Values{"adamId": {"track"}}, nil, "track", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if result.StatusCode != 200 {
		t.Fatalf("status = %d", result.StatusCode)
	}
	choice := router.Choose("track", []int{first, second}, time.Now())
	if len(choice) == 0 || choice[0] != second {
		t.Fatalf("successful lane was not remembered: %v", choice)
	}
}

func TestLaneRouterEnvelopeDeclineTriesSiblingThenReturnsLastRefusal(t *testing.T) {
	decline := func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":-1,"msg":"no account","data":null}`))
	}
	first, closeFirst := laneServer(t, decline)
	defer closeFirst()
	second, closeSecond := laneServer(t, decline)
	defer closeSecond()
	router := NewLaneRouter([]int{first, second}, "127.0.0.1", time.Second)
	result, err := router.Forward(context.Background(), http.MethodGet, "/lyrics", url.Values{"adamId": {"track"}}, nil, "track", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if result.StatusCode != 200 || !envelopeFailed(result.Body) {
		t.Fatalf("result = %#v body=%s", result, result.Body)
	}
}

func TestRouterHandlerStatusIsLiteShapedAndUnion(t *testing.T) {
	status := func(regions ...string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			payload, _ := json.Marshal(map[string]any{"data": map[string]any{"regions": regions}})
			_, _ = w.Write(payload)
		}
	}
	first, closeFirst := laneServer(t, status("jp", "us"))
	defer closeFirst()
	second, closeSecond := laneServer(t, status("us", "gb"))
	defer closeSecond()
	router := NewLaneRouter([]int{first, second}, "127.0.0.1", time.Second)
	handler := RouterHandler(router, func(context.Context) (ReadinessView, error) {
		return ReadinessView{Ports: []int{first, second}}, nil
	})
	request := httptest.NewRequest(http.MethodGet, "/status", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	var payload struct {
		Code int `json:"code"`
		Data struct {
			Regions []string `json:"regions"`
		} `json:"data"`
		ClientCount any `json:"clientCount"`
		Ready       any `json:"ready"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatalf("%s: %v", response.Body.String(), err)
	}
	if payload.Code != 0 || len(payload.Data.Regions) != 3 || payload.ClientCount != nil || payload.Ready != nil {
		t.Fatalf("payload = %s", response.Body.String())
	}
}

func TestRouterHandlerRequiresTrackIdentity(t *testing.T) {
	router := NewLaneRouter(nil, "127.0.0.1", time.Second)
	handler := RouterHandler(router, func(context.Context) (ReadinessView, error) {
		return ReadinessView{}, nil
	})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/m3u8", nil))
	var payload struct {
		Msg string `json:"msg"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Msg == "" || !contains(payload.Msg, "needs an adamId") {
		t.Fatalf("msg = %q", payload.Msg)
	}
}

func contains(text, needle string) bool {
	return strings.Contains(text, needle)
}
