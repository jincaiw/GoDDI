package handler

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jincaiw/GoDDI/internal/api/response"
	"github.com/jincaiw/GoDDI/internal/backup"
	"github.com/jincaiw/GoDDI/internal/rbac"
)

func BackupEvidence(w http.ResponseWriter, r *http.Request) {
	if SystemServices == nil || SystemServices.BackupMgr == nil {
		response.ServiceUnavailable(w, "Backup service unavailable", nil)
		return
	}
	id := chi.URLParam(r, "id")
	m := SystemServices.BackupMgr
	var result any
	var err error
	if r.Method == http.MethodPost {
		var req struct {
			Digest string `json:"digest"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&req) != nil || len(req.Digest) != 64 {
			response.BadRequest(w, "Review the file digest first")
			return
		}
		result, err = m.Rehearse(r.Context(), id, rbac.GetUserID(r.Context()), req.Digest)
	} else {
		result, err = m.Coverage(r.Context(), id)
	}
	switch {
	case err == nil:
		response.OK(w, result)
	case errors.Is(err, backup.ErrChecksum):
		response.Conflict(w, "Checksum changed. Review the backup again.")
	case errors.Is(err, backup.ErrDrillBusy):
		response.Conflict(w, "Another backup operation is running.")
	case errors.Is(err, os.ErrNotExist) || backupNotFound(err):
		response.NotFound(w, "Backup unavailable")
	default:
		response.InternalErrorWithLog(w, "Backup inspection failed", err)
	}
}

type hostOperation struct {
	Operation string       `json:"operation"`
	Missing   []string     `json:"missing"`
	Last      *hostAttempt `json:"last,omitempty"`
}
type hostAttempt struct {
	Stage     string    `json:"stage"`
	At        time.Time `json:"at"`
	Reference string    `json:"reference"`
	Status    string    `json:"status"`
	HTTP      int       `json:"http"`
	Job       string    `json:"job,omitempty"`
}

// Read-only evidence. The existence of a socket or a sealed artifact is
// never a grant to proceed. Do not touch the supervisor or issue challenges.
func HostReadiness(w http.ResponseWriter, r *http.Request) {
	if SystemServices == nil || SystemServices.DB == nil {
		response.ServiceUnavailable(w, "Control storage unavailable", nil)
		return
	}
	info, err := os.Lstat("/run/goddi-control/supervisor.sock")
	socket := err == nil && info.Mode()&os.ModeSocket != 0
	owner := rbac.GetUserID(r.Context())
	if owner == "" {
		owner = rbac.GetUsername(r.Context())
	}
	result, err := hostChecks(r.Context(), SystemServices.DB, owner, os.Getenv("GODDI_HOST_CONTROL") == "enabled", socket)
	if err != nil {
		response.ServiceUnavailable(w, "Readiness unknown", nil)
		return
	}
	response.OK(w, result)
}

func hostChecks(ctx context.Context, db *sql.DB, owner string, enabled, socket bool) ([]hostOperation, error) {
	var evidence, backups, upgrades, routes bool
	err := db.QueryRowContext(ctx, `SELECT
 EXISTS(SELECT 1 FROM control_evidence e JOIN system_artifacts a ON a.id=e.artifact WHERE e.status='pending' AND a.state='sealed' AND a.owner_id=? AND a.kind='fence_evidence' AND (a.expires_at IS NULL OR datetime(a.expires_at)>CURRENT_TIMESTAMP)),
 EXISTS(SELECT 1 FROM backup_jobs WHERE status='completed'),
 EXISTS(SELECT 1 FROM system_artifacts WHERE state='sealed' AND kind='upgrade' AND owner_id=? AND (expires_at IS NULL OR datetime(expires_at)>CURRENT_TIMESTAMP)),
 EXISTS(SELECT 1 FROM notification_routes WHERE enabled=1)`, owner, owner).Scan(&evidence, &backups, &upgrades, &routes)
	if err != nil {
		return nil, err
	}
	var result []hostOperation
	for _, spec := range []struct {
		name, path, prerequisite string
		present                  bool
	}{
		{"pair", "cluster/pair", "", true}, {"takeover", "cluster/takeover", "fence", evidence}, {"recovery", "cluster/recovery", "fence", evidence},
		{"restore", "system/restore", "backup", backups}, {"upgrade", "system/upgrade", "package", upgrades}, {"notification", "system/notification", "route", routes},
	} {
		op := hostOperation{Operation: spec.name, Missing: []string{}}
		if !enabled {
			op.Missing = append(op.Missing, "opt_in")
		}
		if !socket {
			op.Missing = append(op.Missing, "socket")
		}
		if !spec.present {
			op.Missing = append(op.Missing, spec.prerequisite)
		}
		h, err := latestAttempt(ctx, db, spec.path)
		if err != nil {
			return nil, err
		}
		op.Last = h
		result = append(result, op)
	}
	return result, nil
}

func latestAttempt(ctx context.Context, db *sql.DB, path string) (*hostAttempt, error) {
	stage := "execute"
	if path == "system/notification" {
		stage = "test"
	}
	var key string
	var raw []byte
	a := &hostAttempt{Status: "unknown"}
	err := db.QueryRowContext(ctx, `SELECT CASE WHEN scope LIKE ? THEN 'prepare' ELSE ? END,request_key,status,response,created_at FROM control_operations
 WHERE scope LIKE ? OR scope LIKE ? ORDER BY created_at DESC,rowid DESC LIMIT 1`, "%:"+path+"-prepare", stage, "%:"+path+"-prepare", "%:"+path+"-"+stage).Scan(&a.Stage, &key, &a.HTTP, &raw, &a.At)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// Client-defined idempotency keys and operation payloads must not leak
	// across administrators. Match the fingerprint against the original key.
	a.Reference = fmt.Sprintf("%.8x", sha256.Sum256([]byte(key)))
	switch {
	case a.HTTP >= 400 && a.HTTP < 500:
		a.Status = "blocked"
	case a.Stage == "prepare" && a.HTTP == 200:
		var v struct {
			Blocked   *bool     `json:"blocked"`
			ExpiresAt time.Time `json:"expiresAt"`
		}
		if json.Unmarshal(raw, &v) == nil && v.Blocked != nil {
			switch {
			case *v.Blocked:
				a.Status = "blocked"
			case v.ExpiresAt.After(time.Now()):
				a.Status = "prepared"
			default:
				a.Status = "expired"
			}
		}
	case a.HTTP == 202 && a.Stage != "prepare":
		a.Status = "accepted"
		var job struct{ ID, RequestID, Status, CommitState string }
		if json.Unmarshal(raw, &job) == nil && job.RequestID == key && uuid.Validate(job.ID) == nil {
			a.Job = job.ID
			if job.Status == "succeeded" && job.CommitState == "committed" {
				a.Status = "confirmed"
			}
		}
	}
	return a, nil
}
