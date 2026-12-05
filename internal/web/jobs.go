package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/lqvp/amdl_extend/internal/jobs"
)

type queueState struct{ paused atomic.Bool }

func jobPayload(job jobs.Job) map[string]any {
	return map[string]any{
		"id": job.ID, "url": job.ParentURL, "url_type": job.ParentType, "adam_id": job.AdamID,
		"title": job.Title, "codec": job.Codec, "language": job.Language, "force": job.Force,
		"status": job.Status, "skip_reason": job.SkipReason, "parent_id": job.ParentID,
		"progress": job.Progress, "bytes_done": job.BytesDone, "bytes_total": job.BytesTotal,
		"duration_ms": job.DurationMS, "error": job.Error, "created_at": job.CreatedAt,
		"started_at": job.StartedAt, "finished_at": job.FinishedAt, "estimated_bytes": job.EstimatedBytes(),
	}
}

func jobPayloads(rows []jobs.Job) []map[string]any {
	answer := make([]map[string]any, 0, len(rows))
	for _, job := range rows {
		answer = append(answer, jobPayload(job))
	}
	return answer
}

func convertWindow(window map[string]any) (map[string]any, error) {
	answer := make(map[string]any, len(window))
	for key, value := range window {
		answer[key] = value
	}
	if rows, ok := window["jobs"].([]jobs.Job); ok {
		answer["jobs"] = jobPayloads(rows)
	}
	return answer, nil
}

func (server *Server) requireJobs(writer http.ResponseWriter) bool {
	if server.jobs != nil {
		return true
	}
	writeError(writer, http.StatusServiceUnavailable, "job store is unavailable", nil)
	return false
}

func parseInt64Query(request *http.Request, key string) (*int64, error) {
	raw := request.URL.Query().Get(key)
	if raw == "" {
		return nil, nil
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || value < 1 {
		return nil, fmt.Errorf("%s must be a positive integer", key)
	}
	return &value, nil
}

func parseLimit(request *http.Request, fallback, maximum int64) (int64, error) {
	raw := request.URL.Query().Get("limit")
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || value < 1 || value > maximum {
		return 0, fmt.Errorf("limit must be between 1 and %d", maximum)
	}
	return value, nil
}

func (server *Server) listJobs(writer http.ResponseWriter, request *http.Request) {
	if !server.requireJobs(writer) {
		return
	}
	status := optionalQuery(request, "status")
	parent := optionalQuery(request, "parent")
	if status == nil && parent == nil {
		window, err := server.jobs.QueueWindow(100, jobs.QueueWindowActive)
		if err != nil {
			writeError(writer, 500, err.Error(), nil)
			return
		}
		answer, _ := convertWindow(window)
		counts, err := server.jobs.Counts()
		if err != nil {
			writeError(writer, 500, err.Error(), nil)
			return
		}
		answer["counts"] = counts
		writeJSON(writer, 200, answer)
		return
	}
	rows, err := server.jobs.List(status, nil, parent)
	if err != nil {
		writeError(writer, 400, err.Error(), nil)
		return
	}
	writeJSON(writer, 200, map[string]any{"jobs": jobPayloads(rows)})
}

func optionalQuery(request *http.Request, key string) *string {
	values, ok := request.URL.Query()[key]
	if !ok {
		return nil
	}
	return &values[0]
}

func (server *Server) jobCounts(writer http.ResponseWriter, request *http.Request) {
	if !server.requireJobs(writer) {
		return
	}
	counts, err := server.jobs.Counts()
	if err != nil {
		writeError(writer, 500, err.Error(), nil)
		return
	}
	writeJSON(writer, 200, map[string]any{"counts": counts})
}

func (server *Server) pauseJobs(paused bool) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		server.queue.paused.Store(paused)
		writeJSON(writer, 200, map[string]any{"paused": paused})
	}
}

func (server *Server) jobHistory(writer http.ResponseWriter, request *http.Request) {
	if !server.requireJobs(writer) {
		return
	}
	before, err := parseInt64Query(request, "before_id")
	if err != nil {
		writeError(writer, 400, err.Error(), nil)
		return
	}
	limit, err := parseLimit(request, 100, 500)
	if err != nil {
		writeError(writer, 400, err.Error(), nil)
		return
	}
	page, err := server.jobs.HistoryPage(before, limit)
	if err != nil {
		writeError(writer, 500, err.Error(), nil)
		return
	}
	answer, _ := convertWindow(page)
	writeJSON(writer, 200, answer)
}

func (server *Server) activeJobs(writer http.ResponseWriter, request *http.Request) {
	if !server.requireJobs(writer) {
		return
	}
	after, err := parseInt64Query(request, "after_id")
	if err != nil {
		writeError(writer, 400, err.Error(), nil)
		return
	}
	limit, err := parseLimit(request, 500, 5000)
	if err != nil {
		writeError(writer, 400, err.Error(), nil)
		return
	}
	page, err := server.jobs.ActivePage(after, limit)
	if err != nil {
		writeError(writer, 500, err.Error(), nil)
		return
	}
	answer, _ := convertWindow(page)
	writeJSON(writer, 200, answer)
}

func (server *Server) lookupJobs(writer http.ResponseWriter, request *http.Request) {
	if !server.requireJobs(writer) {
		return
	}
	values := request.URL.Query()["ids"]
	if len(values) > 500 {
		writeError(writer, 400, "at most 500 job ids may be hydrated at once.", nil)
		return
	}
	ids := make([]int64, 0, len(values))
	for _, raw := range values {
		for _, piece := range strings.Split(raw, ",") {
			if piece == "" {
				continue
			}
			id, err := strconv.ParseInt(piece, 10, 64)
			if err != nil {
				writeError(writer, 400, "ids must be integers", nil)
				return
			}
			ids = append(ids, id)
		}
	}
	if len(ids) > 500 {
		writeError(writer, 400, "at most 500 job ids may be hydrated at once.", nil)
		return
	}
	rows, err := server.jobs.GetMany(ids)
	if err != nil {
		writeError(writer, 500, err.Error(), nil)
		return
	}
	writeJSON(writer, 200, map[string]any{"jobs": jobPayloads(rows)})
}

func jobIDFromPath(writer http.ResponseWriter, request *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(request.PathValue("job_id"), 10, 64)
	if err != nil || id < 1 {
		writeError(writer, 400, "job id must be a positive integer", nil)
		return 0, false
	}
	return id, true
}

func (server *Server) getJob(writer http.ResponseWriter, request *http.Request) {
	if !server.requireJobs(writer) {
		return
	}
	id, ok := jobIDFromPath(writer, request)
	if !ok {
		return
	}
	job, err := server.jobs.Get(id)
	if err != nil {
		writeError(writer, 500, err.Error(), nil)
		return
	}
	if job == nil {
		writeError(writer, 404, fmt.Sprintf("no job with id %d.", id), nil)
		return
	}
	writeJSON(writer, 200, jobPayload(*job))
}

func (server *Server) deleteJob(writer http.ResponseWriter, request *http.Request) {
	if !server.requireJobs(writer) {
		return
	}
	id, ok := jobIDFromPath(writer, request)
	if !ok {
		return
	}
	job, err := server.jobs.Get(id)
	if err != nil {
		writeError(writer, 500, err.Error(), nil)
		return
	}
	if job == nil {
		writeError(writer, 404, fmt.Sprintf("no job with id %d.", id), nil)
		return
	}
	if job.Status == "running" {
		writeError(writer, 409, "a running job cannot be cancelled from the queue.", nil)
		return
	}
	if err := server.jobs.Mark(id, "cancelled", nil); err != nil {
		writeError(writer, 500, err.Error(), nil)
		return
	}
	job, _ = server.jobs.Get(id)
	writeJSON(writer, 200, jobPayload(*job))
}

func (server *Server) retryJob(writer http.ResponseWriter, request *http.Request) {
	if !server.requireJobs(writer) {
		return
	}
	id, ok := jobIDFromPath(writer, request)
	if !ok {
		return
	}
	job, err := server.jobs.Get(id)
	if err != nil {
		writeError(writer, 500, err.Error(), nil)
		return
	}
	if job == nil {
		writeError(writer, 404, fmt.Sprintf("no job with id %d.", id), nil)
		return
	}
	for _, status := range jobs.ActiveStatuses {
		if job.Status == status {
			writeError(writer, 409, "only a finished job can be retried.", nil)
			return
		}
	}
	if err := server.jobs.Mark(id, "queued", nil); err != nil {
		writeError(writer, 500, err.Error(), nil)
		return
	}
	job, _ = server.jobs.Get(id)
	writeJSON(writer, 200, jobPayload(*job))
}

func (server *Server) requeueJobs(writer http.ResponseWriter, request *http.Request) {
	if !server.requireJobs(writer) {
		return
	}
	var body struct {
		Scope     string  `json:"scope"`
		ParentURL *string `json:"parent_url"`
	}
	body.Scope = "failed"
	_ = json.NewDecoder(http.MaxBytesReader(writer, request.Body, 4096)).Decode(&body)
	var statuses []string
	if body.Scope == "failed" {
		statuses = []string{"failed"}
	} else if body.Scope == "unfinished" {
		statuses = []string{"queued", "waiting", "failed", "skipped", "cancelled"}
	} else {
		writeError(writer, 400, fmt.Sprintf("%q is not a requeue scope. Use one of: failed, unfinished.", body.Scope), nil)
		return
	}
	result, err := server.jobs.Requeue(statuses, body.ParentURL)
	if err != nil {
		writeError(writer, 500, err.Error(), nil)
		return
	}
	writeJSON(writer, 200, map[string]any{"requeued": result.Requeued, "refused": result.Refused})
}

func (server *Server) cancelJobs(writer http.ResponseWriter, request *http.Request) {
	if !server.requireJobs(writer) {
		return
	}
	var body struct {
		ParentURL string `json:"parent_url"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(writer, request.Body, 4096)).Decode(&body)
	if strings.TrimSpace(body.ParentURL) == "" {
		writeError(writer, 400, "`parent_url` is required: it is the group cancel addresses.", nil)
		return
	}
	result, err := server.jobs.CancelPending(body.ParentURL)
	if err != nil {
		writeError(writer, 500, err.Error(), nil)
		return
	}
	writeJSON(writer, 200, map[string]any{"cancelled": result.Cancelled, "refused": result.Refused})
}

func (server *Server) deleteFinishedJobs(writer http.ResponseWriter, request *http.Request) {
	if !server.requireJobs(writer) {
		return
	}
	ids, err := server.jobs.DeleteFinished(optionalQuery(request, "parent_url"))
	server.answerDeleted(writer, ids, err)
}

func (server *Server) deletePendingJobs(writer http.ResponseWriter, request *http.Request) {
	if !server.requireJobs(writer) {
		return
	}
	ids, err := server.jobs.DeletePending()
	server.answerDeleted(writer, ids, err)
}

func (server *Server) answerDeleted(writer http.ResponseWriter, ids []int64, err error) {
	if err != nil {
		writeError(writer, 500, err.Error(), nil)
		return
	}
	writeJSON(writer, 200, map[string]any{"deleted": len(ids), "ids": ids})
}
