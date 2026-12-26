package v2handler

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/backup"
)

// Backup is the v2 Backup object.
type Backup struct {
	ID           string `json:"id"`
	Kind         string `json:"kind"`
	State        string `json:"state"`
	CreatedAt    string `json:"createdAt"`
	ManifestHash string `json:"manifestHash,omitempty"`
}

// BackupList is the GET /api/v2/system/backups response.
type BackupList struct {
	Items      []Backup `json:"items"`
	NextCursor *string  `json:"nextCursor"`
}

// v2BackupKind maps a stored backup type onto the contract's kind enum.
//
// The contract names only config and dr. The product also produces "security"
// backups; those are configuration snapshots (they contain users, roles and
// tokens, not a disaster-recovery bundle), so they are reported as config.
// Mapping them to dr would claim a recovery guarantee the job does not provide.
func v2BackupKind(t string) string {
	switch strings.ToLower(strings.TrimSpace(t)) {
	case "dr":
		return "dr"
	default:
		return "config"
	}
}

// backupCreatedAt converts the store's timestamp into RFC 3339.
func backupCreatedAt(raw string) string {
	raw = strings.TrimSpace(raw)
	return parseLogTime(raw)
}

// manifestHashFrom reads the manifest hash only if it is stored alongside the
// job. A backup with no manifest is reported without the optional field rather
// than with a hash computed from metadata, which would not be a manifest hash.
func manifestHashFrom(detail string) string {
	if detail == "" {
		return ""
	}
	var d struct {
		ManifestHash string `json:"manifestHash"`
	}
	if json.Unmarshal([]byte(detail), &d) != nil {
		return ""
	}
	return d.ManifestHash
}

// ListBackups handles GET /api/v2/system/backups.
func ListBackups(w http.ResponseWriter, r *http.Request) {
	if handler.SystemServices == nil || handler.SystemServices.BackupMgr == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "backup services are not initialized")
		return
	}
	page, pageSize := responsePage(r)
	filter := backup.BackupFilter{
		Type: r.URL.Query().Get("kind"), Status: r.URL.Query().Get("state"),
		Page: page, PageSize: pageSize,
	}
	jobs, total, err := handler.SystemServices.BackupMgr.ListBackups(filter)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "listing backups failed")
		return
	}
	items := make([]Backup, 0, len(jobs))
	for _, j := range jobs {
		if _, err := uuid.Parse(j.ID); err != nil {
			continue
		}
		created := backupCreatedAt(j.CreatedAt)
		if created == "" {
			continue
		}
		items = append(items, Backup{
			ID: j.ID, Kind: v2BackupKind(j.Type), State: j.Status,
			CreatedAt: created, ManifestHash: manifestHashFrom(j.Description),
		})
	}
	var next *string
	if int64(page*pageSize) < total {
		c := strconv.Itoa(page + 1)
		next = &c
	}
	writeV2JSON(w, http.StatusOK, BackupList{Items: items, NextCursor: next})
}

// GetBackup handles GET /api/v2/system/backups/{id}.
func GetBackup(w http.ResponseWriter, r *http.Request) {
	if handler.SystemServices == nil || handler.SystemServices.BackupMgr == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "backup services are not initialized")
		return
	}
	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "backup id must be a UUID")
		return
	}
	j, err := handler.SystemServices.BackupMgr.GetBackup(id)
	if err != nil {
		writeV2Error(w, http.StatusNotFound, "backup not found")
		return
	}
	created := backupCreatedAt(j.CreatedAt)
	if created == "" {
		writeV2Error(w, http.StatusInternalServerError, "the stored backup has no valid timestamp")
		return
	}
	hash := backupDigest(id)
	if hash == "" {
		hash = manifestHashFrom(j.Description)
	}
	writeV2JSON(w, http.StatusOK, Backup{
		ID: j.ID, Kind: v2BackupKind(j.Type), State: j.Status,
		CreatedAt: created, ManifestHash: hash,
	})
}
