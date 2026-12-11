package jobs

import (
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const (
	QueueWindowActive = 500
	BusyTimeoutMS     = 5000
)

var (
	ActiveStatuses   = []string{"queued", "waiting", "running"}
	TerminalStatuses = []string{"done", "failed", "skipped", "cancelled"}
	ParentTypes      = []string{"song", "album", "artist", "playlist"}
	MarkableFields   = []string{"progress", "bytes_done", "bytes_total", "skip_reason", "error"}
)

const jobTableSQL = `
CREATE TABLE IF NOT EXISTS job (
  id           INTEGER PRIMARY KEY,
  url          TEXT    NOT NULL,
  url_type     TEXT    NOT NULL,
  adam_id      TEXT,
  title        TEXT,
  codec        TEXT    NOT NULL,
  language     TEXT,
  force        INTEGER NOT NULL DEFAULT 0,
  status       TEXT    NOT NULL,
  skip_reason  TEXT,
  parent_id    INTEGER REFERENCES job(id),
  progress     REAL,
  bytes_done   INTEGER,
  bytes_total  INTEGER,
  duration_ms  INTEGER,
  error        TEXT,
  created_at   TEXT    NOT NULL,
  started_at   TEXT,
  finished_at  TEXT
)`

const dedupeIndexSQL = `
CREATE UNIQUE INDEX IF NOT EXISTS job_active_dedupe
  ON job(adam_id, codec)
  WHERE status IN ('queued', 'waiting', 'running')`

const statusIndexSQL = "CREATE INDEX IF NOT EXISTS job_status ON job(status, id)"

const urlAdamIndexSQL = "CREATE INDEX IF NOT EXISTS job_url_adam ON job(url, adam_id)"

const jobColumns = "id, url, url_type, adam_id, title, codec, language, force, status, skip_reason, parent_id, progress, bytes_done, bytes_total, duration_ms, error, created_at, started_at, finished_at, album_name, artist_name, leaf_url, storefront"

type StoreError struct{ message string }

func (err *StoreError) Error() string { return err.message }

type NotFound struct {
	JobID  int64
	Status string
}

func (err *NotFound) Error() string {
	if err.Status == "" {
		return fmt.Sprintf("no job with id %d", err.JobID)
	}
	return fmt.Sprintf("no job with id %d to mark %q", err.JobID, err.Status)
}

type IllegalTransition struct {
	JobID  int64
	From   string
	To     string
	Reason string
}

func (err *IllegalTransition) Error() string {
	if err.Reason != "" {
		return err.Reason
	}
	return fmt.Sprintf("job %d is %q, which is finished, and cannot be marked %q", err.JobID, err.From, err.To)
}

type Leaf struct {
	AdamID     string
	Title      string
	AlbumName  string
	ArtistName string
	Codec      string
	Language   string
	URL        string
	Storefront string
	DurationMS *int64
}

type Job struct {
	ID         int64
	ParentID   *int64
	ParentURL  string
	ParentType string
	AdamID     *string
	Title      *string
	Codec      string
	Language   string
	Force      bool
	Status     string
	SkipReason *string
	Progress   *float64
	BytesDone  *int64
	BytesTotal *int64
	DurationMS *int64
	Error      *string
	CreatedAt  string
	StartedAt  *string
	FinishedAt *string
	AlbumName  *string
	ArtistName *string
	LeafURL    *string
	Storefront *string
}

// PersistedLeaf reconstructs the expansion leaf captured when the job was
// created. Rows from before leaf persistence have no album/artist metadata
// and still need a parent re-expansion.
func (job *Job) PersistedLeaf() (*Leaf, bool) {
	if job.AdamID == nil || job.Title == nil || job.AlbumName == nil || job.ArtistName == nil {
		return nil, false
	}
	if *job.AdamID == "" || *job.AlbumName == "" || *job.ArtistName == "" {
		return nil, false
	}
	leaf := &Leaf{
		AdamID:     *job.AdamID,
		Title:      *job.Title,
		AlbumName:  *job.AlbumName,
		ArtistName: *job.ArtistName,
		Codec:      job.Codec,
		Language:   job.Language,
		DurationMS: job.DurationMS,
	}
	if job.LeafURL != nil {
		leaf.URL = *job.LeafURL
	}
	if job.Storefront != nil {
		leaf.Storefront = *job.Storefront
	}
	return leaf, true
}

func (job *Job) EstimatedBytes() *int64 {
	if job.DurationMS == nil || *job.DurationMS <= 0 {
		return nil
	}
	codec := strings.ToLower(job.Codec)
	rate := int64(120000)
	if strings.Contains(codec, "aac") || strings.Contains(codec, "legacy") {
		rate = 32000
	} else if strings.Contains(codec, "atmos") || strings.Contains(codec, "ac3") || strings.Contains(codec, "ec3") {
		rate = 96000
	}
	estimate := *job.DurationMS / 1000 * rate
	return &estimate
}

type BatchResult struct {
	Created      []int64
	Skipped      []int64
	Deduplicated []int64
}

type BatchRefused struct {
	Message string
	Result  BatchResult
}

func (err *BatchRefused) Error() string { return err.Message }

type RequeueResult struct {
	Requeued []int64
	Refused  []int64
}

type CancelResult struct {
	Cancelled []int64
	Refused   []int64
}

type Store struct {
	db *sql.DB
}

func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, storeOpenError(path, err)
	}
	db.SetMaxOpenConns(1)
	store := &Store{db: db}
	statements := []string{
		fmt.Sprintf("PRAGMA busy_timeout = %d", BusyTimeoutMS),
		"PRAGMA foreign_keys = ON",
		"PRAGMA journal_mode = WAL",
		"PRAGMA synchronous = NORMAL",
		jobTableSQL,
		dedupeIndexSQL,
		statusIndexSQL,
		urlAdamIndexSQL,
	}
	for _, statement := range statements {
		if _, err := db.Exec(statement); err != nil {
			_ = db.Close()
			return nil, storeOpenError(path, err)
		}
	}
	for name, declaration := range map[string]string{
		"duration_ms": "INTEGER",
		"album_name":  "TEXT",
		"artist_name": "TEXT",
		"leaf_url":    "TEXT",
		"storefront":  "TEXT",
	} {
		if err := store.ensureColumn(name, declaration); err != nil {
			_ = db.Close()
			return nil, storeOpenError(path, err)
		}
	}
	return store, nil
}

func storeOpenError(path string, err error) error {
	return &StoreError{message: fmt.Sprintf("could not open the job database at %s: %v. The parent directory has to exist and be writable", path, err)}
}

func (store *Store) Close() error { return store.db.Close() }

func (store *Store) ensureColumn(name, declaration string) error {
	rows, err := store.db.Query("PRAGMA table_info(job)")
	if err != nil {
		return err
	}
	defer rows.Close()
	exists := false
	for rows.Next() {
		var cid int
		var columnName, columnType string
		var notNull int
		var defaultValue any
		var pk int
		if err := rows.Scan(&cid, &columnName, &columnType, &notNull, &defaultValue, &pk); err != nil {
			return err
		}
		if columnName == name {
			exists = true
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if exists {
		return nil
	}
	_, err = store.db.Exec(fmt.Sprintf("ALTER TABLE job ADD COLUMN %s %s", name, declaration))
	return err
}

func now() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000-07:00")
}

func contains(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}

func statusIn(statuses []string) (string, []any) {
	ordered := append([]string(nil), statuses...)
	sort.Strings(ordered)
	placeholders := make([]string, len(ordered))
	params := make([]any, len(ordered))
	for index, status := range ordered {
		placeholders[index] = "?"
		params[index] = status
	}
	return "status IN (" + strings.Join(placeholders, ", ") + ")", params
}

func isDedupeViolation(err error) bool {
	message := err.Error()
	return strings.Contains(message, "UNIQUE constraint failed") && strings.Contains(message, "job.adam_id") && strings.Contains(message, "job.codec")
}

func checkKey(leaf Leaf) error {
	if strings.TrimSpace(leaf.AdamID) == "" {
		return fmt.Errorf("leaf adam_id is %q, which cannot be part of a dedup key", leaf.AdamID)
	}
	if strings.TrimSpace(leaf.Codec) == "" {
		return fmt.Errorf("leaf codec is %q, which cannot be part of a dedup key", leaf.Codec)
	}
	return nil
}

func (store *Store) CreateBatch(parentURL, parentType string, leaves []Leaf, force bool) (BatchResult, error) {
	result := BatchResult{Created: []int64{}, Skipped: []int64{}, Deduplicated: []int64{}}
	if !contains(ParentTypes, parentType) {
		return result, fmt.Errorf("parent_type must be one of %v, got %q", ParentTypes, parentType)
	}
	if strings.TrimSpace(parentURL) == "" {
		return result, fmt.Errorf("parent_url is %q, which cannot identify the batch", parentURL)
	}
	stamp := now()
	forceInt := 0
	if force {
		forceInt = 1
	}
	for _, leaf := range leaves {
		if err := checkKey(leaf); err != nil {
			return result, &BatchRefused{Message: err.Error(), Result: result}
		}
		insert := func() (int64, error) {
			inserted, err := store.db.Exec(
				"INSERT INTO job (url, url_type, adam_id, title, codec, language, duration_ms, force, status, created_at, album_name, artist_name, leaf_url, storefront) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'queued', ?, ?, ?, ?, ?)",
				parentURL, parentType, leaf.AdamID, leaf.Title, leaf.Codec, leaf.Language, nullableInt64(leaf.DurationMS), forceInt, stamp,
				leaf.AlbumName, leaf.ArtistName, leaf.URL, leaf.Storefront,
			)
			if err != nil {
				return 0, err
			}
			return inserted.LastInsertId()
		}
		id, err := insert()
		if err != nil {
			if !isDedupeViolation(err) {
				return result, err
			}
			holder, lookupErr := store.holder(leaf)
			if lookupErr != nil {
				return result, lookupErr
			}
			if holder != nil {
				result.Deduplicated = append(result.Deduplicated, *holder)
				continue
			}
			// The holder can finish between the rejected insert and its lookup. In
			// that case the slot is already free, so the leaf itself is retried rather
			// than aborting the rest of the batch.
			id, err = insert()
			if err != nil {
				return result, err
			}
		}
		result.Created = append(result.Created, id)
	}
	return result, nil
}

// CreateSkippedBatch inserts leaves already known to duplicate library
// content straight into the terminal skipped state. The check that produced
// reasonFor ran at enqueue time against a library scan snapshot; because a
// library only grows, a positive duplicate decision there cannot go stale,
// so these rows never need a worker. Rows the snapshot could not know about
// are simply created queued instead and the execution-time check stays the
// authority for them.
func (store *Store) CreateSkippedBatch(parentURL, parentType string, leaves []Leaf, reasonFor func(Leaf) string) ([]int64, error) {
	ids := []int64{}
	if len(leaves) == 0 {
		return ids, nil
	}
	if !contains(ParentTypes, parentType) {
		return ids, fmt.Errorf("parent_type must be one of %v, got %q", ParentTypes, parentType)
	}
	stamp := now()
	for _, leaf := range leaves {
		if err := checkKey(leaf); err != nil {
			return ids, err
		}
		inserted, err := store.db.Exec(
			"INSERT INTO job (url, url_type, adam_id, title, codec, language, duration_ms, force, status, skip_reason, created_at, finished_at, album_name, artist_name, leaf_url, storefront) VALUES (?, ?, ?, ?, ?, ?, ?, 0, 'skipped', ?, ?, ?, ?, ?, ?, ?)",
			parentURL, parentType, leaf.AdamID, leaf.Title, leaf.Codec, leaf.Language, nullableInt64(leaf.DurationMS), reasonFor(leaf), stamp, stamp,
			leaf.AlbumName, leaf.ArtistName, leaf.URL, leaf.Storefront,
		)
		if err != nil {
			return ids, err
		}
		id, err := inserted.LastInsertId()
		if err != nil {
			return ids, err
		}
		ids = append(ids, id)
	}
	return ids, nil
}

func nullableInt64(value *int64) any {
	if value == nil {
		return nil
	}
	return *value
}

func (store *Store) holder(leaf Leaf) (*int64, error) {
	var id int64
	err := store.db.QueryRow(
		"SELECT id FROM job WHERE adam_id = ? AND codec = ? AND status IN ('queued', 'waiting', 'running')",
		leaf.AdamID, leaf.Codec,
	).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &id, nil
}

func (store *Store) ClaimNext(exclude ...int64) (*Job, error) {
	excluded := ""
	params := []any{now()}
	if len(exclude) > 0 {
		placeholders := make([]string, len(exclude))
		for index, id := range exclude {
			placeholders[index] = "?"
			params = append(params, id)
		}
		excluded = " AND id NOT IN (" + strings.Join(placeholders, ", ") + ")"
	}
	query := "UPDATE job SET status = 'running', started_at = ?, error = NULL WHERE id = (SELECT id FROM job WHERE status = 'queued'" + excluded + " ORDER BY id LIMIT 1) RETURNING " + jobColumns
	rows, err := store.db.Query(query, params...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	jobs, err := scanJobs(rows)
	if err != nil {
		return nil, err
	}
	if len(jobs) == 0 {
		return nil, nil
	}
	return &jobs[0], nil
}

func (store *Store) Mark(jobID int64, status string, fields map[string]any) error {
	if !contains(ActiveStatuses, status) && !contains(TerminalStatuses, status) {
		return fmt.Errorf("unknown job status %q", status)
	}
	for name := range fields {
		if !contains(MarkableFields, name) {
			return fmt.Errorf("cannot set %q on a job", name)
		}
	}
	finished := any(nil)
	if contains(TerminalStatuses, status) {
		finished = now()
	}
	assignments := []string{"status = ?", "finished_at = ?"}
	params := []any{status, finished}
	for _, name := range MarkableFields {
		if value, ok := fields[name]; ok {
			assignments = append(assignments, name+" = ?")
			params = append(params, value)
		}
	}
	params = append(params, jobID)
	where := "id = ?"
	guardFinished := contains(ActiveStatuses, status) && status != "queued"
	if guardFinished {
		clause, clauseParams := statusIn(TerminalStatuses)
		where += " AND NOT (" + clause + ")"
		params = append(params, clauseParams...)
	}
	result, err := store.db.Exec("UPDATE job SET "+strings.Join(assignments, ", ")+" WHERE "+where, params...)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected != 0 {
		return nil
	}
	var current string
	err = store.db.QueryRow("SELECT status FROM job WHERE id = ?", jobID).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return &NotFound{JobID: jobID, Status: status}
	}
	if err != nil {
		return err
	}
	return &IllegalTransition{JobID: jobID, From: current, To: status}
}

func (store *Store) ResumeWaiting() (int64, error) {
	result, err := store.db.Exec("UPDATE job SET status = 'queued' WHERE status = 'waiting'")
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func (store *Store) RecoverInterrupted() (int64, error) {
	result, err := store.db.Exec("UPDATE job SET status = 'waiting', started_at = NULL, progress = NULL, bytes_done = NULL, bytes_total = NULL WHERE status = 'running'")
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func (store *Store) AnyWithStatus(statuses []string) (bool, error) {
	if len(statuses) == 0 {
		return false, fmt.Errorf("any_with_status needs at least one status")
	}
	for _, status := range statuses {
		if !contains(ActiveStatuses, status) && !contains(TerminalStatuses, status) {
			return false, fmt.Errorf("unknown job status %q", status)
		}
	}
	clause, params := statusIn(statuses)
	var exists bool
	err := store.db.QueryRow("SELECT EXISTS(SELECT 1 FROM job WHERE "+clause+")", params...).Scan(&exists)
	return exists, err
}

func (store *Store) CancelPending(parentURL string) (CancelResult, error) {
	var result CancelResult
	rows, err := store.db.Query("UPDATE job SET status = 'cancelled', finished_at = ? WHERE url = ? AND status IN ('queued', 'waiting') RETURNING id", now(), parentURL)
	if err != nil {
		return result, err
	}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return result, err
		}
		result.Cancelled = append(result.Cancelled, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return result, err
	}
	rows, err = store.db.Query("SELECT id FROM job WHERE url = ? AND status = 'running'", parentURL)
	if err != nil {
		return result, err
	}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return result, err
		}
		result.Refused = append(result.Refused, id)
	}
	rows.Close()
	sort.Slice(result.Cancelled, func(i, j int) bool { return result.Cancelled[i] < result.Cancelled[j] })
	sort.Slice(result.Refused, func(i, j int) bool { return result.Refused[i] < result.Refused[j] })
	return result, rows.Err()
}

func (store *Store) DeletePending() ([]int64, error) {
	statuses := []string{"queued", "waiting"}
	where, params := statusIn(statuses)
	return store.deleteWhere(where, params)
}

func (store *Store) DeleteFinished(parentURL *string) ([]int64, error) {
	where, params := statusIn(TerminalStatuses)
	if parentURL != nil {
		where += " AND url = ?"
		params = append(params, *parentURL)
	}
	return store.deleteWhere(where, params)
}

func (store *Store) deleteWhere(where string, params []any) ([]int64, error) {
	rows, err := store.db.Query("DELETE FROM job WHERE "+where+" RETURNING id", params...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids, rows.Err()
}

func (store *Store) Requeue(statuses []string, parentURL *string) (RequeueResult, error) {
	var result RequeueResult
	wanted := make([]string, 0, len(statuses))
	for _, status := range statuses {
		if status != "running" && status != "queued" {
			wanted = append(wanted, status)
		}
	}
	if len(wanted) == 0 {
		return result, nil
	}
	where, params := statusIn(wanted)
	if parentURL != nil {
		where += " AND url = ?"
		params = append(params, *parentURL)
	}
	rows, err := store.db.Query("SELECT id, status FROM job WHERE "+where, params...)
	if err != nil {
		return result, err
	}
	type rowState struct {
		id     int64
		status string
	}
	var candidates []rowState
	for rows.Next() {
		var candidate rowState
		if err := rows.Scan(&candidate.id, &candidate.status); err != nil {
			rows.Close()
			return result, err
		}
		candidates = append(candidates, candidate)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return result, err
	}
	for _, candidate := range candidates {
		updated, err := store.db.Exec("UPDATE job SET status = 'queued', error = NULL, skip_reason = NULL, started_at = NULL, finished_at = NULL, progress = NULL, bytes_done = NULL, bytes_total = NULL WHERE id = ? AND status = ?", candidate.id, candidate.status)
		if err != nil {
			if !isDedupeViolation(err) {
				return result, err
			}
			result.Refused = append(result.Refused, candidate.id)
			continue
		}
		affected, err := updated.RowsAffected()
		if err != nil {
			return result, err
		}
		if affected == 0 {
			result.Refused = append(result.Refused, candidate.id)
		} else {
			result.Requeued = append(result.Requeued, candidate.id)
		}
	}
	sort.Slice(result.Requeued, func(i, j int) bool { return result.Requeued[i] < result.Requeued[j] })
	sort.Slice(result.Refused, func(i, j int) bool { return result.Refused[i] < result.Refused[j] })
	return result, nil
}

// QueuedAfter returns up to limit queued rows in claim order after the
// cursor. The queue sweeper walks the whole queue with it.
func (store *Store) QueuedAfter(afterID int64, limit int) ([]Job, error) {
	rows, err := store.db.Query("SELECT "+jobColumns+" FROM job WHERE status = 'queued' AND id > ? ORDER BY id LIMIT ?", afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanJobs(rows)
}

// QueuedWithoutMetadata returns up to limit queued rows that carry no leaf
// metadata yet, in claim order after the cursor. The queue sweeper walks it:
// those are the rows whose duplicate check cannot run locally, because the
// matcher needs the album and artist names a pre-persistence row never stored.
func (store *Store) QueuedWithoutMetadata(afterID int64, limit int) ([]Job, error) {
	rows, err := store.db.Query("SELECT "+jobColumns+" FROM job WHERE status = 'queued' AND album_name IS NULL AND id > ? ORDER BY id LIMIT ?", afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanJobs(rows)
}

// SkipIfQueued atomically moves one queued row into the terminal skipped
// state. The sweep races worker claims, so the transition must only happen
// while the row is still queued; a row a worker already took is left alone.
func (store *Store) SkipIfQueued(jobID int64, reason string) (bool, error) {
	result, err := store.db.Exec(
		"UPDATE job SET status = 'skipped', skip_reason = ?, finished_at = ? WHERE id = ? AND status = 'queued'",
		reason, now(), jobID,
	)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

func (store *Store) Get(jobID int64) (*Job, error) {
	rows, err := store.db.Query("SELECT "+jobColumns+" FROM job WHERE id = ?", jobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	jobs, err := scanJobs(rows)
	if err != nil {
		return nil, err
	}
	if len(jobs) == 0 {
		return nil, nil
	}
	return &jobs[0], nil
}

func (store *Store) GetMany(jobIDs []int64) ([]Job, error) {
	if len(jobIDs) == 0 {
		return nil, nil
	}
	seen := make(map[int64]struct{})
	ids := make([]int64, 0, len(jobIDs))
	for _, id := range jobIDs {
		if _, ok := seen[id]; !ok {
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
	}
	placeholders := make([]string, len(ids))
	params := make([]any, len(ids))
	for index, id := range ids {
		placeholders[index] = "?"
		params[index] = id
	}
	rows, err := store.db.Query("SELECT "+jobColumns+" FROM job WHERE id IN ("+strings.Join(placeholders, ",")+") ORDER BY id", params...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanJobs(rows)
}

func (store *Store) Stats() (map[string]any, error) {
	counts, err := store.Counts()
	if err != nil {
		return nil, err
	}
	nowTime := time.Now().UTC()
	since := nowTime.Add(-31 * time.Minute).Format("2006-01-02T15:04:05.000-07:00")
	rows, err := store.db.Query("SELECT status, finished_at FROM job WHERE finished_at IS NOT NULL AND finished_at >= ?", since)
	if err != nil {
		return nil, err
	}
	type finishedRow struct {
		status string
		at     time.Time
	}
	var finished []finishedRow
	for rows.Next() {
		var status, raw string
		if err := rows.Scan(&status, &raw); err != nil {
			rows.Close()
			return nil, err
		}
		at, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			continue
		}
		finished = append(finished, finishedRow{status: status, at: at.UTC()})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	countSince := func(seconds int64, statuses map[string]bool) int64 {
		cutoff := nowTime.Add(-time.Duration(seconds) * time.Second)
		var count int64
		for _, row := range finished {
			if !row.at.Before(cutoff) && statuses[row.status] {
				count++
			}
		}
		return count
	}
	processed := map[string]bool{"done": true, "skipped": true, "failed": true}
	throughput := map[string]int64{
		"done_1m":      countSince(60, map[string]bool{"done": true}),
		"done_5m":      countSince(300, map[string]bool{"done": true}),
		"done_15m":     countSince(900, map[string]bool{"done": true}),
		"processed_1m": countSince(60, processed),
		"processed_5m": countSince(300, processed),
	}
	buckets := make(map[string]map[string]int64)
	for _, row := range finished {
		minute := row.at.Format("2006-01-02T15:04")
		bucket := buckets[minute]
		if bucket == nil {
			bucket = map[string]int64{"done": 0, "skipped": 0, "failed": 0}
			buckets[minute] = bucket
		}
		if _, ok := bucket[row.status]; ok {
			bucket[row.status]++
		}
	}
	start := nowTime.Add(-29 * time.Minute).Truncate(time.Minute)
	series := make([]map[string]any, 0, 30)
	for offset := 0; offset < 30; offset++ {
		minute := start.Add(time.Duration(offset) * time.Minute).Format("2006-01-02T15:04")
		bucket := buckets[minute]
		if bucket == nil {
			bucket = map[string]int64{"done": 0, "skipped": 0, "failed": 0}
		}
		series = append(series, map[string]any{"minute": minute, "done": bucket["done"], "skipped": bucket["skipped"], "failed": bucket["failed"]})
	}
	return map[string]any{"counts": counts, "throughput": throughput, "per_minute": series}, nil
}

func (store *Store) MaxJobID() (int64, error) {
	var id int64
	err := store.db.QueryRow("SELECT COALESCE(MAX(id), 0) FROM job").Scan(&id)
	return id, err
}

func (store *Store) Counts() (map[string]int64, error) {
	rows, err := store.db.Query("SELECT status, COUNT(*) FROM job GROUP BY status")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := make(map[string]int64)
	for rows.Next() {
		var status string
		var count int64
		if err := rows.Scan(&status, &count); err != nil {
			return nil, err
		}
		counts[status] = count
	}
	var total int64
	for _, count := range counts {
		total += count
	}
	counts["total"] = total
	return counts, rows.Err()
}

func (store *Store) QueueWindow(terminalLimit, activeLimit int64) (map[string]any, error) {
	if terminalLimit < 1 || terminalLimit > 1000 {
		return nil, fmt.Errorf("terminal_limit must be between 1 and 1000")
	}
	if activeLimit < 1 || activeLimit > 5000 {
		return nil, fmt.Errorf("active_limit must be between 1 and 5000")
	}
	activeClause, activeParams := statusIn(ActiveStatuses)
	activeJobs, err := store.queryJobs("SELECT "+jobColumns+" FROM job WHERE "+activeClause+" ORDER BY id LIMIT ?", append(activeParams, activeLimit+1)...)
	if err != nil {
		return nil, err
	}
	activeHasMore := int64(len(activeJobs)) > activeLimit
	if activeHasMore {
		activeJobs = activeJobs[:activeLimit]
	}
	terminalClause, terminalParams := statusIn(TerminalStatuses)
	terminalJobs, err := store.queryJobs("SELECT "+jobColumns+" FROM job WHERE "+terminalClause+" ORDER BY id DESC LIMIT ?", append(terminalParams, terminalLimit+1)...)
	if err != nil {
		return nil, err
	}
	historyHasMore := int64(len(terminalJobs)) > terminalLimit
	if historyHasMore {
		terminalJobs = terminalJobs[:terminalLimit]
	}
	all := append([]Job(nil), activeJobs...)
	for index := len(terminalJobs) - 1; index >= 0; index-- {
		all = append(all, terminalJobs[index])
	}
	sort.Slice(all, func(i, j int) bool { return all[i].ID < all[j].ID })
	var historyBefore any
	if len(terminalJobs) > 0 {
		historyBefore = terminalJobs[len(terminalJobs)-1].ID
	}
	var activeAfter any
	if len(activeJobs) > 0 {
		activeAfter = activeJobs[len(activeJobs)-1].ID
	}
	return map[string]any{"jobs": all, "history_has_more": historyHasMore, "history_before_id": historyBefore, "active_has_more": activeHasMore, "active_after_id": activeAfter}, nil
}

func (store *Store) ActivePage(afterID *int64, limit int64) (map[string]any, error) {
	if limit < 1 || limit > 5000 {
		return nil, fmt.Errorf("limit must be between 1 and 5000")
	}
	where, params := statusIn(ActiveStatuses)
	if afterID != nil {
		where += " AND id > ?"
		params = append(params, *afterID)
	}
	jobs, err := store.queryJobs("SELECT "+jobColumns+" FROM job WHERE "+where+" ORDER BY id LIMIT ?", append(params, limit+1)...)
	if err != nil {
		return nil, err
	}
	hasMore := int64(len(jobs)) > limit
	if hasMore {
		jobs = jobs[:limit]
	}
	var cursor any
	if len(jobs) > 0 {
		cursor = jobs[len(jobs)-1].ID
	} else if afterID != nil {
		cursor = *afterID
	}
	return map[string]any{"jobs": jobs, "has_more": hasMore, "after_id": cursor}, nil
}

func (store *Store) HistoryPage(beforeID *int64, limit int64) (map[string]any, error) {
	if limit < 1 || limit > 500 {
		return nil, fmt.Errorf("history page limit must be between 1 and 500")
	}
	where, params := statusIn(TerminalStatuses)
	if beforeID != nil {
		where += " AND id < ?"
		params = append(params, *beforeID)
	}
	jobs, err := store.queryJobs("SELECT "+jobColumns+" FROM job WHERE "+where+" ORDER BY id DESC LIMIT ?", append(params, limit+1)...)
	if err != nil {
		return nil, err
	}
	hasMore := int64(len(jobs)) > limit
	if hasMore {
		jobs = jobs[:limit]
	}
	for left, right := 0, len(jobs)-1; left < right; left, right = left+1, right-1 {
		jobs[left], jobs[right] = jobs[right], jobs[left]
	}
	var cursor any
	if len(jobs) > 0 {
		cursor = jobs[0].ID
	}
	return map[string]any{"jobs": jobs, "has_more": hasMore, "before_id": cursor}, nil
}

func (store *Store) SetDuration(jobID int64, durationMS *int64) error {
	if durationMS == nil || *durationMS == 0 {
		return nil
	}
	_, err := store.db.Exec("UPDATE job SET duration_ms = ? WHERE id = ? AND duration_ms IS NULL", *durationMS, jobID)
	return err
}

func (store *Store) SetDurations(parentURL string, durations map[string]int64) (int64, error) {
	tx, err := store.db.Begin()
	if err != nil {
		return 0, err
	}
	var updated int64
	for adamID, duration := range durations {
		if adamID == "" || duration == 0 {
			continue
		}
		result, err := tx.Exec("UPDATE job SET duration_ms = ? WHERE url = ? AND adam_id = ? AND duration_ms IS NULL", duration, parentURL, adamID)
		if err != nil {
			_ = tx.Rollback()
			return 0, err
		}
		count, err := result.RowsAffected()
		if err != nil {
			_ = tx.Rollback()
			return 0, err
		}
		updated += count
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return updated, nil
}

// StripLeafMetadata clears the persisted leaf columns of one row. It exists
// so tests can build rows shaped like the ones written before leaf
// persistence existed; production code never needs it.
func (store *Store) StripLeafMetadata(jobID int64) error {
	_, err := store.db.Exec("UPDATE job SET album_name = NULL, artist_name = NULL, leaf_url = NULL, storefront = NULL WHERE id = ?", jobID)
	return err
}

// BackfillLeafMetadata writes expansion leaf metadata into rows that predate
// leaf persistence, keyed by parent URL and adam_id. Once a row carries its
// leaf it never needs a parent re-expansion again, so this runs only where
// album_name is still missing.
func (store *Store) BackfillLeafMetadata(parentURL string, leaves []Leaf) (int64, error) {
	var pending int64
	if err := store.db.QueryRow("SELECT COUNT(*) FROM job WHERE url = ? AND album_name IS NULL", parentURL).Scan(&pending); err != nil {
		return 0, err
	}
	if pending == 0 {
		return 0, nil
	}
	tx, err := store.db.Begin()
	if err != nil {
		return 0, err
	}
	var updated int64
	for _, leaf := range leaves {
		if leaf.AdamID == "" {
			continue
		}
		result, err := tx.Exec(
			"UPDATE job SET album_name = ?, artist_name = ?, leaf_url = ?, storefront = ? WHERE url = ? AND adam_id = ? AND codec = ? AND album_name IS NULL",
			leaf.AlbumName, leaf.ArtistName, leaf.URL, leaf.Storefront, parentURL, leaf.AdamID, leaf.Codec,
		)
		if err != nil {
			_ = tx.Rollback()
			return 0, err
		}
		count, err := result.RowsAffected()
		if err != nil {
			_ = tx.Rollback()
			return 0, err
		}
		updated += count
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return updated, nil
}

func (store *Store) ExportRows(kind string) ([]Job, error) {
	statuses := TerminalStatuses
	order := "DESC"
	if kind == "queue" {
		statuses = ActiveStatuses
		order = "ASC"
	}
	where, params := statusIn(statuses)
	return store.queryJobs("SELECT "+jobColumns+" FROM job WHERE "+where+" ORDER BY id "+order, params...)
}

func (store *Store) List(status *string, parentID *int64, parentURL *string) ([]Job, error) {
	var clauses []string
	var params []any
	if status != nil {
		if !contains(ActiveStatuses, *status) && !contains(TerminalStatuses, *status) {
			return nil, fmt.Errorf("unknown job status %q", *status)
		}
		clauses = append(clauses, "status = ?")
		params = append(params, *status)
	}
	if parentID != nil {
		clauses = append(clauses, "parent_id = ?")
		params = append(params, *parentID)
	}
	if parentURL != nil {
		if strings.TrimSpace(*parentURL) == "" {
			return nil, fmt.Errorf("parent_url is %q, which cannot be a filter", *parentURL)
		}
		clauses = append(clauses, "url = ?")
		params = append(params, *parentURL)
	}
	where := ""
	if len(clauses) > 0 {
		where = " WHERE " + strings.Join(clauses, " AND ")
	}
	return store.queryJobs("SELECT "+jobColumns+" FROM job"+where+" ORDER BY id", params...)
}

func (store *Store) queryJobs(query string, params ...any) ([]Job, error) {
	rows, err := store.db.Query(query, params...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanJobs(rows)
}

func scanJobs(rows *sql.Rows) ([]Job, error) {
	jobs := make([]Job, 0)
	for rows.Next() {
		var job Job
		var parentID, bytesDone, bytesTotal, durationMS sql.NullInt64
		var adamID, title, skipReason, errorText, startedAt, finishedAt sql.NullString
		var language sql.NullString
		var progress sql.NullFloat64
		var force int64
		var albumName, artistName, leafURL, storefront sql.NullString
		err := rows.Scan(
			&job.ID, &job.ParentURL, &job.ParentType, &adamID, &title, &job.Codec, &language,
			&force, &job.Status, &skipReason, &parentID, &progress, &bytesDone, &bytesTotal,
			&durationMS, &errorText, &job.CreatedAt, &startedAt, &finishedAt,
			&albumName, &artistName, &leafURL, &storefront,
		)
		if err != nil {
			return nil, err
		}
		job.ParentID = int64Ptr(parentID)
		job.AdamID = stringPtr(adamID)
		job.Title = stringPtr(title)
		job.Language = language.String
		job.Force = force != 0
		job.SkipReason = stringPtr(skipReason)
		job.Progress = float64Ptr(progress)
		job.BytesDone = int64Ptr(bytesDone)
		job.BytesTotal = int64Ptr(bytesTotal)
		job.DurationMS = int64Ptr(durationMS)
		job.Error = stringPtr(errorText)
		job.StartedAt = stringPtr(startedAt)
		job.FinishedAt = stringPtr(finishedAt)
		job.AlbumName = stringPtr(albumName)
		job.ArtistName = stringPtr(artistName)
		job.LeafURL = stringPtr(leafURL)
		job.Storefront = stringPtr(storefront)
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

func stringPtr(value sql.NullString) *string {
	if !value.Valid {
		return nil
	}
	return &value.String
}

func int64Ptr(value sql.NullInt64) *int64 {
	if !value.Valid {
		return nil
	}
	return &value.Int64
}

func float64Ptr(value sql.NullFloat64) *float64 {
	if !value.Valid {
		return nil
	}
	return &value.Float64
}
