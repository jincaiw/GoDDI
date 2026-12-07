package v2handler

import (
	"database/sql"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/handler"
)

// AuditEvent is the v2 AuditEvent object.
type AuditEvent struct {
	ID        string `json:"id"`
	Actor     string `json:"actor"`
	Action    string `json:"action"`
	ObjectID  string `json:"objectId,omitempty"`
	CreatedAt string `json:"createdAt"`
	Result    string `json:"result"`
	Hash      string `json:"hash"`
}

// AuditEventList is the GET /api/v2/audit/events response.
type AuditEventList struct {
	Items      []AuditEvent `json:"items"`
	NextCursor *string      `json:"nextCursor"`
}

// v2AuditResult maps the stored success flag onto the contract's result.
func v2AuditResult(success bool) string {
	if success {
		return "success"
	}
	return "failure"
}

// auditCreatedAt formats the stored timestamp as RFC 3339.
func auditCreatedAt(raw string) string {
	raw = strings.TrimSpace(raw)
	for _, layout := range []string{
		time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05",
	} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC().Format(time.RFC3339)
		}
	}
	return ""
}

// ListAuditEvents handles GET /api/v2/audit/events.
//
// Rows written before the hash chain existed have no hash. They are left out:
// the contract requires a hash for tamper detection, and emitting an empty or
// recomputed one would claim an integrity guarantee that was never recorded.
func ListAuditEvents(w http.ResponseWriter, r *http.Request) {
	if handler.SystemServices == nil || handler.SystemServices.DB == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "system services are not initialized")
		return
	}
	db := handler.SystemServices.DB
	page, pageSize := responsePage(r)
	rows, err := db.Query(`
		SELECT id, COALESCE(username, user_id, ''), action, COALESCE(resource_id, ''),
		       created_at, success, COALESCE(entry_hash, '')
		FROM audit_logs ORDER BY created_at DESC, id DESC LIMIT ? OFFSET ?`,
		pageSize, (page-1)*pageSize)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "listing audit events failed")
		return
	}
	defer rows.Close()
	items := make([]AuditEvent, 0, pageSize)
	for rows.Next() {
		var e AuditEvent
		var created string
		var success int
		var hash sql.NullString
		if err := rows.Scan(&e.ID, &e.Actor, &e.Action, &e.ObjectID,
			&created, &success, &hash); err != nil {
			writeV2Error(w, http.StatusInternalServerError, "reading an audit event failed")
			return
		}
		if _, err := uuid.Parse(e.ID); err != nil {
			continue
		}
		if !hash.Valid || len(hash.String) != 64 {
			continue
		}
		e.Hash = hash.String
		e.CreatedAt = auditCreatedAt(created)
		if e.CreatedAt == "" {
			continue
		}
		e.Result = v2AuditResult(success != 0)
		items = append(items, e)
	}
	if err := rows.Err(); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading audit events failed")
		return
	}
	var next *string
	if len(items) == pageSize {
		c := strconv.Itoa(page + 1)
		next = &c
	}
	writeV2JSON(w, http.StatusOK, AuditEventList{Items: items, NextCursor: next})
}

// GetAuditEvent handles GET /api/v2/audit/events/{id}.
//
// A row with no chain hash is not found rather than returned without one: the
// contract requires a hash, and a recomputed value would not be the recorded
// integrity link.
func GetAuditEvent(w http.ResponseWriter, r *http.Request) {
	if handler.SystemServices == nil || handler.SystemServices.DB == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "system services are not initialized")
		return
	}
	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "event id must be a UUID")
		return
	}
	var e AuditEvent
	var created string
	var success int
	var hash sql.NullString
	if err := handler.SystemServices.DB.QueryRow(`
		SELECT id, COALESCE(username, user_id, ''), action, COALESCE(resource_id, ''),
		       created_at, success, COALESCE(entry_hash, '')
		FROM audit_logs WHERE id = ?`, id).
		Scan(&e.ID, &e.Actor, &e.Action, &e.ObjectID, &created, &success, &hash); err != nil {
		writeV2Error(w, http.StatusNotFound, "audit event not found")
		return
	}
	if !hash.Valid || len(hash.String) != 64 {
		writeV2Error(w, http.StatusNotFound,
			"this event predates the hash chain and has no recorded integrity link")
		return
	}
	e.Hash = hash.String
	e.CreatedAt = auditCreatedAt(created)
	if e.CreatedAt == "" {
		writeV2Error(w, http.StatusInternalServerError, "the event has no readable timestamp")
		return
	}
	e.Result = v2AuditResult(success != 0)
	writeV2JSON(w, http.StatusOK, e)
}
