// Package wrappers owns the process supervision and multi-lane routing around the
// upstream wrapper binary. The wrapper itself stays an external dependency.
package wrappers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

const AffinityTTL = 30 * time.Minute

var RoutedPaths = map[string]bool{
	"/m3u8": true, "/key": true, "/lyrics": true, "/webplayback": true, "/license": true,
}

const terminalNoAccount = "no such account"

type ReadinessView struct {
	Ports  []int
	States map[int]string
}

func (view ReadinessView) Refusal(path string) string {
	if len(view.States) == 0 {
		return fmt.Sprintf("no wrapper lane can serve %s: none is ready", path)
	}
	ports := make([]int, 0, len(view.States))
	for port := range view.States {
		ports = append(ports, port)
	}
	sort.Ints(ports)
	parts := make([]string, 0, len(ports))
	allNoAccount := true
	for _, port := range ports {
		kind := view.States[port]
		parts = append(parts, fmt.Sprintf("%d=%s", port, kind))
		if kind != "no-account" {
			allNoAccount = false
		}
	}
	detail := strings.Join(parts, ", ")
	if allNoAccount {
		return fmt.Sprintf("no such account: no Apple account is logged in on any wrapper lane, so %s cannot be served. Log in on the queue page and the hub will resume the job (%s).", path, detail)
	}
	return fmt.Sprintf("no wrapper lane can serve %s: no lane is ready (%s). The hub parks the job and retries it when a lane can serve.", path, detail)
}

type LaneUnavailable struct{ Message string }

func (err LaneUnavailable) Error() string { return err.Message }

type affinityEntry struct {
	port    int
	expires time.Time
}

type LaneRouter struct {
	ports  []int
	host   string
	client *http.Client
	rand   *rand.Rand

	mu       sync.Mutex
	affinity map[string]affinityEntry
}

func NewLaneRouter(lanes []int, host string, timeout time.Duration) *LaneRouter {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return &LaneRouter{
		ports: append([]int(nil), lanes...), host: host,
		client: &http.Client{Timeout: timeout},
		rand:   rand.New(rand.NewSource(time.Now().UnixNano())), affinity: map[string]affinityEntry{},
	}
}

func (router *LaneRouter) LanePorts() []int { return append([]int(nil), router.ports...) }

func (router *LaneRouter) forgetStale(now time.Time) {
	for key, entry := range router.affinity {
		if !entry.expires.After(now) {
			delete(router.affinity, key)
		}
	}
}

func (router *LaneRouter) preferredLocked(key string, available []int, now time.Time) (int, bool) {
	entry, ok := router.affinity[key]
	if !ok || !entry.expires.After(now) {
		return 0, false
	}
	for _, port := range available {
		if port == entry.port {
			return port, true
		}
	}
	return 0, false
}

func (router *LaneRouter) Choose(key string, available []int, now time.Time) []int {
	router.mu.Lock()
	defer router.mu.Unlock()
	router.forgetStale(now)
	preferred, ok := router.preferredLocked(key, available, now)
	rest := make([]int, 0, len(available))
	for _, port := range available {
		if !ok || port != preferred {
			rest = append(rest, port)
		}
	}
	router.rand.Shuffle(len(rest), func(i, j int) { rest[i], rest[j] = rest[j], rest[i] })
	if !ok {
		return rest
	}
	return append([]int{preferred}, rest...)
}

func (router *LaneRouter) reserve(key string, available []int, now time.Time) int {
	router.mu.Lock()
	defer router.mu.Unlock()
	router.forgetStale(now)
	if preferred, ok := router.preferredLocked(key, available, now); ok {
		return preferred
	}
	rest := append([]int(nil), available...)
	router.rand.Shuffle(len(rest), func(i, j int) { rest[i], rest[j] = rest[j], rest[i] })
	first := rest[0]
	router.affinity[key] = affinityEntry{port: first, expires: now.Add(AffinityTTL)}
	return first
}

func (router *LaneRouter) Remember(key string, port int, now time.Time) {
	router.mu.Lock()
	router.affinity[key] = affinityEntry{port: port, expires: now.Add(AffinityTTL)}
	router.mu.Unlock()
}

func (router *LaneRouter) Forget(key string) {
	router.mu.Lock()
	delete(router.affinity, key)
	router.mu.Unlock()
}

type ForwardResult struct {
	StatusCode  int
	Body        []byte
	ContentType string
}

func (router *LaneRouter) Forward(ctx context.Context, method, path string, params url.Values, body []byte, key string, available []int, refusal string) (ForwardResult, error) {
	ports := append([]int(nil), available...)
	if available == nil {
		ports = router.LanePorts()
	}
	if len(ports) == 0 {
		if refusal == "" {
			refusal = fmt.Sprintf("no wrapper lane can serve %s: none is ready", path)
		}
		return ForwardResult{}, LaneUnavailable{refusal}
	}
	router.reserve(key, ports, time.Now())
	var lastAnswer *ForwardResult
	var lastErr error
	for _, port := range router.Choose(key, ports, time.Now()) {
		target := url.URL{Scheme: "http", Host: fmt.Sprintf("%s:%d", router.host, port), Path: path, RawQuery: params.Encode()}
		request, err := http.NewRequestWithContext(ctx, method, target.String(), bytes.NewReader(body))
		if err != nil {
			return ForwardResult{}, err
		}
		response, err := router.client.Do(request)
		if err != nil {
			lastErr = err
			continue
		}
		content, readErr := io.ReadAll(response.Body)
		response.Body.Close()
		if readErr != nil {
			lastErr = readErr
			continue
		}
		if response.StatusCode >= 500 {
			lastErr = fmt.Errorf("%d answered %d for %s", port, response.StatusCode, path)
			continue
		}
		answer := ForwardResult{StatusCode: response.StatusCode, Body: content, ContentType: response.Header.Get("Content-Type")}
		if answer.ContentType == "" {
			answer.ContentType = "application/json"
		}
		if response.StatusCode >= 200 && response.StatusCode < 300 && envelopeFailed(content) {
			copyAnswer := answer
			lastAnswer = &copyAnswer
			continue
		}
		router.Remember(key, port, time.Now())
		return answer, nil
	}
	router.Forget(key)
	if lastAnswer != nil {
		return *lastAnswer, nil
	}
	if lastErr != nil {
		return ForwardResult{}, LaneUnavailable{fmt.Sprintf("no wrapper lane could serve %s: %v", path, lastErr)}
	}
	return ForwardResult{}, LaneUnavailable{fmt.Sprintf("no wrapper lane could serve %s", path)}
}

func envelopeFailed(content []byte) bool {
	var payload map[string]any
	if err := json.Unmarshal(content, &payload); err != nil {
		return true
	}
	code, ok := payload["code"].(float64)
	return !ok || int(code) != 0
}

type ReadyViewFunc func(context.Context) (ReadinessView, error)

func RouterHandler(router *LaneRouter, ready ReadyViewFunc) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/status", func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet {
			writeRouterError(writer, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		view, err := readyView(request.Context(), ready)
		if err != nil {
			writeRouterError(writer, http.StatusOK, err.Error())
			return
		}
		regions := []string{}
		seen := map[string]bool{}
		answered := false
		for _, port := range view.Ports {
			statusURL := fmt.Sprintf("http://%s:%d/status", router.host, port)
			req, err := http.NewRequestWithContext(request.Context(), http.MethodGet, statusURL, nil)
			if err != nil {
				continue
			}
			resp, err := router.client.Do(req)
			if err != nil {
				continue
			}
			var payload struct {
				Data struct {
					Regions []string `json:"regions"`
				} `json:"data"`
			}
			err = json.NewDecoder(resp.Body).Decode(&payload)
			resp.Body.Close()
			if err != nil {
				continue
			}
			answered = true
			for _, region := range payload.Data.Regions {
				if !seen[region] {
					seen[region] = true
					regions = append(regions, region)
				}
			}
		}
		if !answered {
			writeRouterError(writer, http.StatusOK, "no wrapper lane answered")
			return
		}
		data, _ := json.Marshal(map[string]any{"regions": regions})
		writer.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(writer, `{"code":0,"msg":"SUCCESS","data":%s}`, data)
	})
	mux.HandleFunc("/", func(writer http.ResponseWriter, request *http.Request) {
		path := request.URL.Path
		if !RoutedPaths[path] || (request.Method != http.MethodGet && request.Method != http.MethodPost) {
			writeRouterError(writer, http.StatusOK, fmt.Sprintf("%s is not served by the lane router", path))
			return
		}
		params := request.URL.Query()
		key := params.Get("adamId")
		var body []byte
		if request.Method == http.MethodPost {
			body, _ = io.ReadAll(request.Body)
			if key == "" && len(body) != 0 {
				var payload map[string]any
				if json.Unmarshal(body, &payload) == nil {
					if value, ok := payload["adamId"].(string); ok {
						key = value
					}
				}
			}
		}
		if key == "" {
			writeRouterError(writer, http.StatusOK, fmt.Sprintf("%s needs an adamId so the same lane serves one track", path))
			return
		}
		view, err := readyView(request.Context(), ready)
		if err != nil {
			writeRouterError(writer, http.StatusOK, err.Error())
			return
		}
		result, err := router.Forward(request.Context(), request.Method, path, params, body, key, view.Ports, view.Refusal(path))
		if err != nil {
			var unavailable LaneUnavailable
			if errors.As(err, &unavailable) {
				writeRouterError(writer, http.StatusOK, unavailable.Error())
				return
			}
			writeRouterError(writer, http.StatusOK, err.Error())
			return
		}
		writer.Header().Set("Content-Type", result.ContentType)
		writer.WriteHeader(result.StatusCode)
		_, _ = writer.Write(result.Body)
	})
	return mux
}

func readyView(ctx context.Context, ready ReadyViewFunc) (ReadinessView, error) {
	view, err := ready(ctx)
	if err != nil {
		return view, err
	}
	if view.States == nil {
		view.States = map[int]string{}
		for _, port := range view.Ports {
			view.States[port] = "serving"
		}
	}
	return view, nil
}

func writeRouterError(writer http.ResponseWriter, status int, message string) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)
	_ = json.NewEncoder(writer).Encode(map[string]any{"code": -1, "msg": message, "data": nil})
}
