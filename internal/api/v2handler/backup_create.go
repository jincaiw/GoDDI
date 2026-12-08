package v2handler

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/api/v2contract"
	"github.com/jincaiw/GoDDI/internal/backup"
)

// CreateBackup handles POST /api/v2/system/backups.
//
// The product's backup manager runs synchronously and returns the job in its
// final state, so the v2 job is succeeded/failed accordingly rather than
// pending. The contract's "dr" kind has no product equivalent and is refused:
// reporting a config snapshot as dr would claim a recovery guarantee it does
// not provide.
func CreateBackup(w http.ResponseWriter, r *http.Request) {
	key, err := v2contract.IdempotencyKey(r)
	if err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	if handler.SystemServices == nil || handler.SystemServices.BackupMgr == nil ||
		handler.SystemServices.DB == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "backup services are not initialized")
		return
	}
	scope := "post-system-backups"
	digest := requestDigest(r)
	if prior, err := findIdempotent(handler.SystemServices.DB, boundScope(r, scope), key, digest); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	} else if prior != nil {
		replayStoredJob(w, prior)
		return
	}
	var body struct {
		Kind string `json:"kind"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a JSON body with kind is required")
		return
	}
	if strings.TrimSpace(body.Kind) != "config" {
		writeV2Error(w, http.StatusBadRequest,
			"only config backups are available; this build has no dr backup implementation")
		return
	}

	job, err := handler.SystemServices.BackupMgr.CreateBackup(backup.BackupOptions{Type: "config"})
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "creating the backup failed")
		return
	}
	if _, err := uuid.Parse(job.ID); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "the backup job has no contract-valid id")
		return
	}

	status := "failed"
	switch job.Status {
	case "completed":
		status = "succeeded"
	case "running":
		status = "running"
	case "pending":
		status = "pending"
	}
	now := time.Now().UTC().Format(time.RFC3339)
	result := map[string]any{
		"kind": "backup", "resourceId": nil, "revision": nil, "artifactId": nil,
		"summary": "backup " + job.ID + " " + job.Status,
	}
	var problem any
	if status == "failed" {
		problem = v2contract.Problem{
			Type: "about:blank", Title: "Backup failed", Status: http.StatusAccepted,
			Code: "BACKUP_FAILED", RequestID: key, Detail: job.Error,
		}
	}
	v2Job := Job{
		ID: job.ID, Status: status, RequestID: key,
		CreatedAt: now, UpdatedAt: now, Result: result, Problem: problem,
		CommitState: "committed",
	}
	if err := saveJob(handler.SystemServices.DB, &v2Job, ""); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "recording the backup job failed")
		return
	}
	payload, err := json.Marshal(v2Job)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "encoding the job failed")
		return
	}
	if err := saveIdempotent(handler.SystemServices.DB, boundScope(r, scope), key, digest,
		http.StatusAccepted, payload); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	w.Header().Set("Location", "/api/v2/jobs/"+v2Job.ID)
	writeV2JSON(w, http.StatusAccepted, v2Job)
}
