package web

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/lqvp/amdl_extend/internal/events"
)

const websocketHeartbeat = 20 * time.Second

type frameResult struct {
	frame string
	err   error
}

func (server *Server) streamJobs(writer http.ResponseWriter, request *http.Request) {
	connection, err := websocket.Accept(writer, request, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	defer func() { _ = connection.CloseNow() }()
	origin := request.Header.Get("Origin")
	if origin != "" {
		parsed, err := url.Parse(origin)
		if err != nil || !strings.EqualFold(parsed.Host, request.Host) {
			_ = connection.Close(4403, "cross-origin WebSocket refused")
			return
		}
	}
	if !server.sessions.Authenticated(request) {
		_ = connection.Close(4401, "authentication required")
		return
	}
	if server.deps.Events == nil || server.deps.RecentLog == nil {
		_ = connection.Close(1011, "event stream is unavailable")
		return
	}

	subscription, err := server.deps.Events.Subscribe("jobs", false, func() (any, error) {
		return server.jobsSnapshot()
	})
	if err != nil {
		_ = connection.Close(1011, "snapshot unavailable")
		return
	}
	defer subscription.Close()

	streamCtx, stopStream := context.WithCancel(context.Background())
	defer stopStream()
	frames := make(chan frameResult, 4)
	go func() {
		for {
			frame, err := subscription.Next(streamCtx)
			result := frameResult{frame: frame, err: err}
			select {
			case frames <- result:
			case <-streamCtx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()

	disconnected := make(chan struct{}, 1)
	go func() {
		for {
			if _, _, err := connection.Read(streamCtx); err != nil {
				disconnected <- struct{}{}
				return
			}
		}
	}()

	idle := time.NewTimer(websocketHeartbeat)
	defer idle.Stop()
	resetIdle := func() {
		if !idle.Stop() {
			select {
			case <-idle.C:
			default:
			}
		}
		idle.Reset(websocketHeartbeat)
	}
	for {
		if !server.sessions.Authenticated(request) {
			_ = connection.Close(4401, "authentication expired")
			return
		}
		select {
		case <-disconnected:
			return
		case result := <-frames:
			if !server.sessions.Authenticated(request) {
				_ = connection.Close(4401, "authentication expired")
				return
			}
			if result.err != nil {
				var overrun *events.SubscriberOverrun
				if errors.As(result.err, &overrun) {
					_ = connection.Close(1013, "event backlog exceeded")
				}
				return
			}
			if !writeSocketText(request.Context(), connection, result.frame) {
				return
			}
			resetIdle()
		case <-idle.C:
			if !server.sessions.Authenticated(request) {
				_ = connection.Close(4401, "authentication expired")
				return
			}
			if !writeSocketText(request.Context(), connection, `{"kind":"heartbeat"}`) {
				return
			}
			resetIdle()
		}
	}
}

func writeSocketText(ctx context.Context, connection *websocket.Conn, frame string) bool {
	writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return connection.Write(writeCtx, websocket.MessageText, []byte(frame)) == nil
}

func (server *Server) jobsSnapshot() (map[string]any, error) {
	window, err := server.jobs.QueueWindow(100, 500)
	if err != nil {
		return nil, err
	}
	answer, err := convertWindow(window)
	if err != nil {
		return nil, err
	}
	counts, err := server.jobs.Counts()
	if err != nil {
		return nil, err
	}
	logSnapshot := map[string]any{"epoch": "", "lines": []any{}}
	if server.deps.RecentLog != nil {
		logSnapshot = server.deps.RecentLog.Snapshot()
	}
	return map[string]any{
		"kind": "snapshot", "jobs": answer["jobs"],
		"history_has_more": answer["history_has_more"], "history_before_id": answer["history_before_id"],
		"active_has_more": answer["active_has_more"], "active_after_id": answer["active_after_id"],
		"counts": counts, "queue_paused": server.queue.paused.Load(), "log": logSnapshot,
	}, nil
}
