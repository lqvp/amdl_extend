package web

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lqvp/amdl_extend/internal/jobs"
	"github.com/lqvp/amdl_extend/internal/resolver"
)

type queueState struct{ paused atomic.Bool }

func JobPayload(job jobs.Job) map[string]any {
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
		answer = append(answer, JobPayload(job))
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

func (server *Server) publishEvent(data any) {
	if server.deps.Events != nil {
		_ = server.deps.Events.Publish("jobs", data)
	}
}

func (server *Server) publishJob(jobID int64) {
	if server.deps.PublishJob != nil {
		server.deps.PublishJob(jobID)
	}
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
		if server.deps.SetPaused != nil {
			server.deps.SetPaused(paused)
		}
		server.publishEvent(map[string]any{"kind": "queue-control", "paused": paused})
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
	writeJSON(writer, 200, JobPayload(*job))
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
	server.publishJob(id)
	writeJSON(writer, 200, JobPayload(*job))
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
	server.publishJob(id)
	writeJSON(writer, 200, JobPayload(*job))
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
	for _, id := range result.Requeued {
		server.publishJob(id)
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
	for _, id := range result.Cancelled {
		server.publishJob(id)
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
	if len(ids) != 0 {
		server.publishEvent(map[string]any{"kind": "deleted", "ids": ids})
	}
	writeJSON(writer, 200, map[string]any{"deleted": len(ids), "ids": ids})
}

var jobColumns = []string{"id", "url", "url_type", "adam_id", "title", "codec", "language", "force", "status", "skip_reason", "parent_id", "progress", "bytes_done", "bytes_total", "duration_ms", "error", "created_at", "started_at", "finished_at"}

func exportRowValue(payload map[string]any, column string) any {
	value := payload[column]
	if pointer, ok := value.(*string); ok {
		if pointer == nil {
			return nil
		}
		return *pointer
	}
	if pointer, ok := value.(*int64); ok {
		if pointer == nil {
			return nil
		}
		return *pointer
	}
	if pointer, ok := value.(*float64); ok {
		if pointer == nil {
			return nil
		}
		return *pointer
	}
	return value
}

func exportCell(value any) string {
	switch typed := value.(type) {
	case nil:
		return ""
	case bool:
		if typed {
			return "1"
		}
		return "0"
	default:
		return fmt.Sprint(typed)
	}
}

func (server *Server) exportJobs(writer http.ResponseWriter, request *http.Request) {
	if !server.requireJobs(writer) {
		return
	}
	query := request.URL.Query()
	kind := "history"
	if values, present := query["kind"]; present {
		kind = values[0]
	}
	format := "csv"
	if values, present := query["format"]; present {
		format = values[0]
	}
	if kind != "queue" && kind != "history" {
		writeError(writer, 400, fmt.Sprintf("%q is not an export kind. Use 'queue' or 'history'.", kind), nil)
		return
	}
	if format != "csv" && format != "json" {
		writeError(writer, 400, fmt.Sprintf("%q is not an export format. Use 'csv' or 'json'.", format), nil)
		return
	}
	rows, err := server.jobs.ExportRows(kind)
	if err != nil {
		writeError(writer, 500, err.Error(), nil)
		return
	}
	payloads := jobPayloads(rows)
	if format == "json" {
		writeJSON(writer, 200, payloads)
		return
	}
	var body bytes.Buffer
	body.WriteString("\ufeff")
	output := csv.NewWriter(&body)
	if err := output.Write(jobColumns); err != nil {
		writeError(writer, 500, err.Error(), nil)
		return
	}
	for _, payload := range payloads {
		record := make([]string, len(jobColumns))
		for index, column := range jobColumns {
			record[index] = exportCell(exportRowValue(payload, column))
		}
		if err := output.Write(record); err != nil {
			writeError(writer, 500, err.Error(), nil)
			return
		}
	}
	output.Flush()
	if err := output.Error(); err != nil {
		writeError(writer, 500, err.Error(), nil)
		return
	}
	writer.Header().Set("Content-Type", "text/csv; charset=utf-8")
	writer.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="amd-hub-%s-%s.csv"`, kind, time.Now().UTC().Format("20060102150405")+"Z"))
	writer.WriteHeader(200)
	_, _ = writer.Write(body.Bytes())
}

var acceptedCodecs = map[string]bool{"alac": true, "ec3": true, "ac3": true, "aac-binaural": true, "aac-downmix": true, "aac": true}

type createJobsBody struct {
	URLs     []string `json:"urls"`
	Codec    string   `json:"codec"`
	Language string   `json:"language"`
	Force    bool     `json:"force"`
}

type enqueueOutcome struct {
	created      []int64
	skipped      []int64
	deduplicated []int64
	rejected     []string
	problems     []map[string]any
}

func parentTypeFor(rawURL string, leafCount int) string {
	if parsed := resolver.ParseAppleMusicURL(rawURL); parsed != nil {
		for _, kind := range jobs.ParentTypes {
			if parsed.Type == kind {
				return kind
			}
		}
	}
	if parsedURL, err := url.Parse(rawURL); err == nil {
		for _, part := range strings.Split(parsedURL.Path, "/") {
			for _, kind := range jobs.ParentTypes {
				if part == kind {
					return kind
				}
			}
		}
	}
	if leafCount == 1 {
		return "song"
	}
	return "album"
}

func rejectedName(leaves []jobs.Leaf, rawURL string) string {
	for index, leaf := range leaves {
		if strings.TrimSpace(leaf.AdamID) == "" || strings.TrimSpace(leaf.Codec) == "" {
			if strings.TrimSpace(leaf.Title) != "" {
				return strings.TrimSpace(leaf.Title)
			}
			return fmt.Sprintf("track %d of %s", index+1, rawURL)
		}
	}
	return "a track of " + rawURL
}

func problemDetail(err error) string {
	message := strings.TrimSpace(err.Error())
	if message == "" {
		message = "no detail"
	}
	first := strings.Split(message, "\n")[0]
	if len(first) > 300 {
		first = first[:300]
	}
	return first
}

func (server *Server) createJobs(writer http.ResponseWriter, request *http.Request) {
	if !server.requireJobs(writer) {
		return
	}
	var body createJobsBody
	if err := json.NewDecoder(http.MaxBytesReader(writer, request.Body, 128*1024)).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(writer, http.StatusRequestEntityTooLarge, "request body is too large; split the URLs into chunks of at most 500 at a time", nil)
		} else {
			writeError(writer, 400, "request body must be a JSON object", nil)
		}
		return
	}
	if len(body.URLs) == 0 {
		writeError(writer, 400, "no URLs were given, so there is nothing to queue. `urls` is a list of Apple Music links -- a song, album, playlist or artist.", nil)
		return
	}
	if len(body.URLs) > 500 {
		writeError(writer, 400, "at most 500 URLs may be queued at once", nil)
		return
	}
	if !acceptedCodecs[body.Codec] {
		writeError(writer, 400, fmt.Sprintf("codec %q is not one this client can rip (aac, aac-binaural, aac-downmix, ac3, alac, ec3).", body.Codec), nil)
		return
	}
	if server.deps.Catalog == nil {
		writeError(writer, 503, "the downloader client is not started, so there is nothing to expand a URL against. This is a startup failure, not a bad request; the log says why.", nil)
		return
	}
	language := strings.TrimSpace(body.Language)
	if language == "" && server.deps.DefaultLanguage != nil {
		language = strings.TrimSpace(server.deps.DefaultLanguage())
	}
	if language == "" {
		writeError(writer, 400, "no language was given and the client's own config does not name one. It is asked for rather than defaulted: the library on disk was written with whatever this client was configured with, and metadata in a different language would never match a file name.", nil)
		return
	}

	outcomes := make([]enqueueOutcome, len(body.URLs))
	gate := make(chan struct{}, 5)
	var wg sync.WaitGroup
	for index, rawURL := range body.URLs {
		wg.Add(1)
		go func(index int, original string) {
			defer wg.Done()
			select {
			case gate <- struct{}{}:
				defer func() { <-gate }()
			case <-request.Context().Done():
				outcomes[index].problems = []map[string]any{{"url": original, "detail": request.Context().Err().Error()}}
				return
			}
			cleaned := strings.TrimSpace(original)
			leaves, err := resolver.Expand(request.Context(), cleaned, body.Codec, language, server.deps.Catalog)
			if err != nil {
				outcomes[index].problems = []map[string]any{{"url": original, "detail": problemDetail(err)}}
				return
			}
			if len(leaves) == 0 {
				outcomes[index].problems = []map[string]any{{"url": original, "detail": "that URL named no tracks -- an empty album, playlist or artist, which is an answer rather than a failure."}}
				return
			}
			parentType := parentTypeFor(cleaned, len(leaves))
			duplicates := []jobs.Leaf{}
			reasons := map[string]string{}
			if !body.Force && server.deps.PrescanDuplicate != nil {
				kept := make([]jobs.Leaf, 0, len(leaves))
				for _, leaf := range leaves {
					reason, duplicate := server.deps.PrescanDuplicate(request.Context(), leaf)
					if duplicate {
						duplicates = append(duplicates, leaf)
						reasons[leaf.AdamID+":"+leaf.Codec] = reason
						continue
					}
					kept = append(kept, leaf)
				}
				leaves = kept
			}
			if len(duplicates) > 0 {
				skippedIDs, skipErr := server.jobs.CreateSkippedBatch(cleaned, parentType, duplicates, func(leaf jobs.Leaf) string {
					return reasons[leaf.AdamID+":"+leaf.Codec]
				})
				if skipErr != nil {
					outcomes[index].problems = append(outcomes[index].problems, map[string]any{"url": original, "detail": problemDetail(skipErr)})
				} else {
					outcomes[index].skipped = append(outcomes[index].skipped, skippedIDs...)
				}
			}
			if len(leaves) == 0 {
				return
			}
			result, err := server.jobs.CreateBatch(cleaned, parentType, leaves, body.Force)
			if err != nil {
				var refused *jobs.BatchRefused
				if errors.As(err, &refused) {
					result = refused.Result
					outcomes[index].rejected = append(outcomes[index].rejected, rejectedName(leaves, cleaned))
					outcomes[index].problems = append(outcomes[index].problems, map[string]any{"url": original, "detail": refused.Error()})
				} else {
					outcomes[index].problems = []map[string]any{{"url": original, "detail": problemDetail(err)}}
					return
				}
			}
			outcomes[index].created = append(outcomes[index].created, result.Created...)
			outcomes[index].deduplicated = append(outcomes[index].deduplicated, result.Deduplicated...)
			if server.deps.RememberLeaves != nil && len(result.Created) > 0 {
				_ = server.deps.RememberLeaves(leaves, result.Created)
			}
			if server.deps.PublishBatch != nil {
				server.deps.PublishBatch(cleaned, result.Created, result.Deduplicated)
			}
		}(index, rawURL)
	}
	wg.Wait()

	created := []int64{}
	skipped := []int64{}
	deduplicated := []int64{}
	rejected := []string{}
	problems := []map[string]any{}
	for _, outcome := range outcomes {
		created = append(created, outcome.created...)
		skipped = append(skipped, outcome.skipped...)
		deduplicated = append(deduplicated, outcome.deduplicated...)
		rejected = append(rejected, outcome.rejected...)
		problems = append(problems, outcome.problems...)
	}
	answer := map[string]any{"created": created, "skipped": skipped, "deduplicated": deduplicated, "rejected": rejected}
	if len(problems) > 0 {
		answer["problems"] = problems
		if len(created) == 0 && len(skipped) == 0 && len(deduplicated) == 0 {
			answer["detail"] = problems[0]["detail"]
			answer["url"] = problems[0]["url"]
			writeJSON(writer, 400, answer)
			return
		}
	}
	writeJSON(writer, 200, answer)
}
