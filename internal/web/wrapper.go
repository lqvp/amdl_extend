package web

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lqvp/amdl_extend/internal/wrappers"
)

const noAccountDetail = "no account is logged in on the wrapper: it is up and answering /status, but regions is empty, so it cannot serve a download. Log in from this page; the wrapper itself is ready, so there is nothing to wait for."
const notRunningDetail = "no wrapper is running. Start it from this page; if it was started and stopped, the reason is in the log below."

type WrapperRuntimeState struct {
	mu           sync.Mutex
	startupError string
	pending2FA   map[int]wrappers.LoginChallenge
}

func NewWrapperRuntimeState() *WrapperRuntimeState {
	return &WrapperRuntimeState{pending2FA: map[int]wrappers.LoginChallenge{}}
}

func (state *WrapperRuntimeState) SetStartupError(message string) {
	state.mu.Lock()
	state.startupError = message
	state.mu.Unlock()
}

func (state *WrapperRuntimeState) StartupError() string {
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.startupError
}

func (state *WrapperRuntimeState) setChallenge(lane int, challenge wrappers.LoginChallenge) {
	state.mu.Lock()
	state.pending2FA[lane] = challenge
	state.mu.Unlock()
}

func (state *WrapperRuntimeState) challenge(lane int) (wrappers.LoginChallenge, bool) {
	state.mu.Lock()
	defer state.mu.Unlock()
	challenge, ok := state.pending2FA[lane]
	return challenge, ok
}

func (state *WrapperRuntimeState) popChallenge(lane int) {
	state.mu.Lock()
	delete(state.pending2FA, lane)
	state.mu.Unlock()
}

func (state *WrapperRuntimeState) clearChallenges() {
	state.mu.Lock()
	state.pending2FA = map[int]wrappers.LoginChallenge{}
	state.mu.Unlock()
}

func (state *WrapperRuntimeState) pendingLanes() []int {
	state.mu.Lock()
	defer state.mu.Unlock()
	lanes := make([]int, 0, len(state.pending2FA))
	for lane := range state.pending2FA {
		lanes = append(lanes, lane)
	}
	return lanes
}

func classifySupervisorFailure(message string) string {
	if strings.Contains(message, "no account is logged in on the wrapper") {
		return "no-account"
	}
	return "unavailable"
}

func (server *Server) wrapperPool(writer http.ResponseWriter) *wrappers.Pool {
	if server.deps.WrapperPool == nil || server.deps.WrapperState == nil {
		writeError(writer, 503, "wrapper supervision is unavailable", nil)
		return nil
	}
	return server.deps.WrapperPool
}

func observePool(ctx context.Context, pool *wrappers.Pool) wrappers.Readiness {
	verdicts := pool.LaneReadiness(ctx)
	if len(verdicts) == 0 {
		return wrappers.Readiness{Kind: "down", Detail: "no wrapper lane is configured"}
	}
	best := verdicts[0]
	priority := map[string]int{"down": 0, "unreachable": 1, "no-account": 2, "fatal": 3, "serving": 4}
	regionsSeen := map[string]bool{}
	regions := []string{}
	for _, verdict := range verdicts {
		for _, region := range verdict.Regions {
			if !regionsSeen[region] {
				regionsSeen[region] = true
				regions = append(regions, region)
			}
		}
		if priority[verdict.Kind] > priority[best.Kind] {
			best = verdict
		}
	}
	best.Regions = regions
	if len(regions) != 0 {
		best.Kind = "serving"
	}
	return best
}

func wrapperStatePayload(running, adopted bool, pid int, readiness wrappers.Readiness, startupError, failureDetail, reason, deviceID string, port int) map[string]any {
	if readiness.Regions == nil {
		readiness.Regions = []string{}
	}
	var problem, detail any
	if running {
		if readiness.Kind == "no-account" {
			problem, detail = "no-account", noAccountDetail
		} else if readiness.Kind == "unreachable" || readiness.Kind == "fatal" {
			problem = "unavailable"
			if failureDetail != "" {
				detail = failureDetail
			} else {
				detail = readiness.Detail
			}
		}
	} else {
		detail = failureDetail
		if detail == "" || detail == nil {
			detail = startupError
		}
		if detail == "" || detail == nil {
			detail = notRunningDetail
		}
		problem = "unavailable"
		if failureDetail == "" && startupError != "" {
			problem = classifySupervisorFailure(startupError)
		}
	}
	var reasonValue any
	if reason != "" {
		reasonValue = reason
	}
	return map[string]any{
		"running": running, "adopted": adopted, "pid": pid, "port": port,
		"regions": readiness.Regions, "ready": problem == nil, "problem": problem,
		"reason": reasonValue, "device_id": deviceID, "detail": detail,
	}
}

func wrapperPayload(lane *wrappers.Supervisor, readiness wrappers.Readiness, startupError string, port int) map[string]any {
	if port == 0 {
		port = lane.BoundPort()
	}
	return wrapperStatePayload(lane.Running(), lane.Adopted(), lane.PID(), readiness, startupError, lane.FailureDetail(), lane.FatalKind(), lane.DeviceID(), port)
}

func (server *Server) poolPayload(ctx context.Context, pool *wrappers.Pool) map[string]any {
	lane := pool.RippingLane()
	pid := lane.PID()
	if len(pool.Lanes()) != 1 {
		pid = 0
	}
	reason := ""
	deviceID := lane.DeviceID()
	for _, candidate := range pool.Lanes() {
		if kind := candidate.FatalKind(); kind != "" {
			reason = kind
			deviceID = candidate.DeviceID()
			break
		}
	}
	return wrapperStatePayload(pool.Running(), lane.Adopted(), pid, observePool(ctx, pool), server.deps.WrapperState.StartupError(), pool.FailureDetail(), reason, deviceID, pool.BoundPort())
}

func laneEntry(pool *wrappers.Pool, index int, lane *wrappers.Supervisor, readiness wrappers.Readiness) map[string]any {
	port := lane.BoundPort()
	if index < len(pool.Specs()) {
		port = pool.Specs()[index].Port
	}
	entry := wrapperPayload(lane, readiness, "", port)
	entry["id"] = pool.Specs()[index].ID()
	entry["index"] = index
	return entry
}

func (server *Server) laneState(ctx context.Context, pool *wrappers.Pool, index int) map[string]any {
	lane := pool.Lane(index)
	return laneEntry(pool, index, lane, wrappers.ObserveReadiness(ctx, lane))
}

func (server *Server) noSuchLane(writer http.ResponseWriter, pool *wrappers.Pool, index int) {
	count := len(pool.Lanes())
	writeError(writer, 404, "there is no lane "+strconv.Itoa(index)+": this hub is configured with "+strconv.Itoa(count)+" lane(s), numbered 0 to "+strconv.Itoa(count-1)+". GET /api/wrapper/lanes lists them.", map[string]any{"problem": "no-such-lane"})
}

func laneIndex(request *http.Request) int {
	index, err := strconv.Atoi(request.PathValue("index"))
	if err != nil {
		return -1
	}
	return index
}

func (server *Server) validLane(writer http.ResponseWriter, pool *wrappers.Pool, index int) bool {
	if index < 0 || index >= len(pool.Lanes()) {
		server.noSuchLane(writer, pool, index)
		return false
	}
	return true
}

func (server *Server) wrapperStart(writer http.ResponseWriter, request *http.Request) {
	pool := server.wrapperPool(writer)
	if pool == nil {
		return
	}
	if err := pool.Start(request.Context()); err != nil {
		message := err.Error()
		server.deps.WrapperState.SetStartupError(message)
		writeError(writer, 502, message, map[string]any{"problem": classifySupervisorFailure(message)})
		return
	}
	server.deps.WrapperState.SetStartupError("")
	writeJSON(writer, 200, server.poolPayload(request.Context(), pool))
}

func (server *Server) wrapperStop(writer http.ResponseWriter, request *http.Request) {
	pool := server.wrapperPool(writer)
	if pool == nil {
		return
	}
	server.deps.WrapperState.clearChallenges()
	_ = pool.Stop(request.Context())
	server.deps.WrapperState.SetStartupError("")
	writeJSON(writer, 200, server.poolPayload(request.Context(), pool))
}

func (server *Server) wrapperRestart(writer http.ResponseWriter, request *http.Request) {
	pool := server.wrapperPool(writer)
	if pool == nil {
		return
	}
	_ = pool.Stop(request.Context())
	server.wrapperStart(writer, request)
}

func decodeJSONBody(writer http.ResponseWriter, request *http.Request, target any) bool {
	request.Body = http.MaxBytesReader(writer, request.Body, 4096)
	if err := json.NewDecoder(request.Body).Decode(target); err != nil && err.Error() != "EOF" {
		writeError(writer, 400, "invalid JSON body", nil)
		return false
	}
	return true
}

func (server *Server) wrapperLogin(writer http.ResponseWriter, request *http.Request) {
	server.loginOnLane(writer, request, 0)
}

func (server *Server) laneLogin(writer http.ResponseWriter, request *http.Request) {
	server.loginOnLane(writer, request, laneIndex(request))
}

func (server *Server) loginOnLane(writer http.ResponseWriter, request *http.Request, index int) {
	pool := server.wrapperPool(writer)
	if pool == nil || !server.validLane(writer, pool, index) {
		return
	}
	body := struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}{}
	if !decodeJSONBody(writer, request, &body) {
		return
	}
	challenge, err := pool.Lane(index).Login(request.Context(), body.Username, body.Password)
	if err != nil {
		server.finishLogin(writer, request, pool, index, err)
		return
	}
	server.deps.WrapperState.setChallenge(index, challenge)
	writeJSON(writer, 200, map[string]any{
		"challenge_id": challenge.ID,
		"expires_at":   float64(challenge.ExpiresAt.UnixMilli()) / 1000,
		"expires_in":   max(0.0, time.Until(challenge.ExpiresAt).Seconds()),
	})
}

func (server *Server) finishLogin(writer http.ResponseWriter, request *http.Request, pool *wrappers.Pool, index int, loginError error) {
	lane := pool.Lane(index)
	_ = lane.Stop(request.Context())
	if err := lane.Start(request.Context()); err != nil {
		message := err.Error()
		if index == 0 {
			server.deps.WrapperState.SetStartupError(message)
		}
		extra := map[string]any{"problem": classifySupervisorFailure(message)}
		if loginError != nil {
			extra["login_error"] = loginError.Error()
		}
		writeError(writer, 502, message, extra)
		return
	}
	if index == 0 {
		server.deps.WrapperState.SetStartupError("")
	}
	resumed := 0
	if server.deps.ResumeWaiting != nil {
		resumed = server.deps.ResumeWaiting()
	}
	current := wrapperPayload(lane, wrappers.ObserveReadiness(request.Context(), lane), "", 0)
	if current["problem"] != nil {
		extra := map[string]any{"problem": current["problem"]}
		if loginError != nil {
			extra["login_error"] = loginError.Error()
		}
		detail, _ := current["detail"].(string)
		writeError(writer, 502, detail, extra)
		return
	}
	writeJSON(writer, 200, map[string]any{"ok": true, "wrapper": current, "resumed": resumed})
}

func (server *Server) wrapper2FA(writer http.ResponseWriter, request *http.Request) {
	lanes := server.deps.WrapperState.pendingLanes()
	if len(lanes) == 0 {
		writeError(writer, 400, "there is no 2FA code waiting for one. Start the login again: either the previous attempt was superseded, or that account needs no code at all.", map[string]any{"problem": "no-challenge"})
		return
	}
	if len(lanes) > 1 {
		writeError(writer, 409, "multiple lanes have a 2FA code waiting, so this route will not choose one for you. Submit the code to the lane whose login asked for it with POST /api/wrapper/lanes/{index}/login/2fa.", map[string]any{"problem": "ambiguous-lane", "lanes": lanes})
		return
	}
	server.submit2FAOnLane(writer, request, lanes[0])
}

func (server *Server) lane2FA(writer http.ResponseWriter, request *http.Request) {
	server.submit2FAOnLane(writer, request, laneIndex(request))
}

func (server *Server) submit2FAOnLane(writer http.ResponseWriter, request *http.Request, index int) {
	pool := server.wrapperPool(writer)
	if pool == nil || !server.validLane(writer, pool, index) {
		return
	}
	body := struct {
		ChallengeID string `json:"challenge_id"`
		Code        string `json:"code"`
	}{}
	if !decodeJSONBody(writer, request, &body) {
		return
	}
	challenge, ok := server.deps.WrapperState.challenge(index)
	if !ok {
		writeError(writer, 400, "there is no 2FA code waiting for lane "+strconv.Itoa(index)+". Start the login again: either the previous attempt was superseded, or that account needs no code at all.", map[string]any{"problem": "no-challenge"})
		return
	}
	if strings.TrimSpace(body.Code) == "" {
		writeError(writer, 400, "the 2FA code is empty, so there is nothing to hand the wrapper.", nil)
		return
	}
	err := pool.Lane(index).Submit2FA(challenge.ID, strings.TrimSpace(body.Code))
	if err != nil {
		server.deps.WrapperState.popChallenge(index)
		writeError(writer, 400, err.Error(), map[string]any{"problem": "rejected"})
		return
	}
	server.deps.WrapperState.popChallenge(index)
	server.finishLogin(writer, request, pool, index, nil)
}

func (server *Server) wrapperLanes(writer http.ResponseWriter, request *http.Request) {
	pool := server.wrapperPool(writer)
	if pool == nil {
		return
	}
	verdicts := pool.LaneReadiness(request.Context())
	lanes := make([]map[string]any, 0, len(verdicts))
	for index, lane := range pool.Lanes() {
		lanes = append(lanes, laneEntry(pool, index, lane, verdicts[index]))
	}
	ripping := 0
	if server.deps.PoolStatus != nil {
		ripping, _ = server.deps.PoolStatus()
	}
	writeJSON(writer, 200, map[string]any{"ripping": ripping, "lanes": lanes})
}

func (server *Server) laneLifecycle(writer http.ResponseWriter, request *http.Request) {
	pool := server.wrapperPool(writer)
	if pool == nil {
		return
	}
	index := laneIndex(request)
	if !server.validLane(writer, pool, index) {
		return
	}
	lane := pool.Lane(index)
	action := request.PathValue("action")
	if action != "start" && action != "stop" && action != "restart" {
		writeError(writer, 404, "unknown lane action", nil)
		return
	}
	if action == "stop" || action == "restart" {
		server.deps.WrapperState.popChallenge(index)
		_ = lane.Stop(request.Context())
	}
	if action != "stop" {
		if err := lane.Start(request.Context()); err != nil {
			message := err.Error()
			writeError(writer, 502, message, map[string]any{"problem": classifySupervisorFailure(message)})
			return
		}
	}
	writeJSON(writer, 200, server.laneState(request.Context(), pool, index))
}

func (server *Server) wrapperStatus(writer http.ResponseWriter, request *http.Request) {
	pool := server.wrapperPool(writer)
	if pool == nil {
		return
	}
	counts, err := server.jobs.Counts()
	if err != nil {
		writeError(writer, 500, err.Error(), nil)
		return
	}
	librarySummary := map[string]any{"roots": server.settings.LibraryRoots, "degraded_roots": []string{}, "per_root": []int{}, "albums": 0, "scanning": true}
	if server.deps.LibrarySnapshot != nil {
		if scan := server.deps.LibrarySnapshot(); scan != nil {
			librarySummary = map[string]any{"roots": scan.Roots, "degraded_roots": scan.Degraded(), "per_root": scan.PerRoot(), "albums": len(scan.Albums), "scanning": false}
		}
	}
	poolRunning, poolLimit := 0, server.settings.RipConcurrency
	if server.deps.PoolStatus != nil {
		poolRunning, poolLimit = server.deps.PoolStatus()
	}
	writeJSON(writer, 200, map[string]any{
		"wrapper": server.poolPayload(request.Context(), pool), "library": librarySummary,
		"queue": counts, "queue_paused": server.queue.paused.Load(), "pool": map[string]any{"ripping": poolRunning, "limit": poolLimit},
		"dedup_artist_scope": server.settings.DedupArtistScope,
	})
}
