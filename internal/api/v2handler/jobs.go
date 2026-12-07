package v2handler

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/handler"
)

// jobFromRow reads a stored job. result and problem are nullable; they are
// reported as null, never as empty objects, so a client cannot mistake "no
// result yet" for "a result with no fields".
func jobFromRow(scan func(...any) error) (Job, error) {
	var j Job
	var result, problem, revisionID sql.NullString
	if err := scan(&j.ID, &j.RequestID, &j.Status, &j.CommitState,
		&result, &problem, &revisionID, &j.CreatedAt, &j.UpdatedAt); err != nil {
		return j, err
	}
	if result.Valid {
		var v any
		if json.Unmarshal([]byte(result.String), &v) == nil {
			j.Result = v
		}
	}
	if problem.Valid {
		var v any
		if json.Unmarshal([]byte(problem.String), &v) == nil {
			j.Problem = v
		}
	}
	return j, nil
}

// ListJobs handles GET /api/v2/jobs.
func ListJobs(w http.ResponseWriter, r *http.Request) {
	if handler.SystemServices == nil || handler.SystemServices.DB == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "system services are not initialized")
		return
	}
	db := handler.SystemServices.DB
	page, pageSize := responsePage(r)
	rows, err := db.Query(`
		SELECT job_id, request_id, status, commit_state, result, problem, revision_id, created_at, updated_at
		FROM v2_jobs ORDER BY created_at DESC, job_id DESC LIMIT ? OFFSET ?`,
		pageSize, (page-1)*pageSize)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "listing jobs failed")
		return
	}
	defer rows.Close()
	items := make([]Job, 0, pageSize)
	for rows.Next() {
		j, err := jobFromRow(rows.Scan)
		if err != nil {
			writeV2Error(w, http.StatusInternalServerError, "reading a job failed")
			return
		}
		items = append(items, j)
	}
	if err := rows.Err(); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading jobs failed")
		return
	}
	var next *string
	if len(items) == pageSize {
		c := strconv.Itoa(page + 1)
		next = &c
	}
	writeV2JSON(w, http.StatusOK, struct {
		Items      []Job   `json:"items"`
		NextCursor *string `json:"nextCursor"`
	}{Items: items, NextCursor: next})
}

// GetJob handles GET /api/v2/jobs/{id}.
func GetJob(w http.ResponseWriter, r *http.Request) {
	if handler.SystemServices == nil || handler.SystemServices.DB == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "system services are not initialized")
		return
	}
	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "job id must be a UUID")
		return
	}
	j, err := jobFromRow(handler.SystemServices.DB.QueryRow(`
		SELECT job_id, request_id, status, commit_state, result, problem, revision_id, created_at, updated_at
		FROM v2_jobs WHERE job_id = ?`, id).Scan)
	if err != nil {
		writeV2Error(w, http.StatusNotFound, "job not found")
		return
	}
	writeV2JSON(w, http.StatusOK, j)
}
