package v2handler

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/api/v2contract"
	"github.com/jincaiw/GoDDI/internal/rbac"
)

// RequestLeaseRelease handles POST /api/v2/dhcp/leases/{id}/release-request.
//
// The operation records intent only. A lease may still be serving a client, so
// this handler neither changes its status nor frees its address; that would
// let a management-plane request silently break a live binding. The durable
// release path or conservative expiry does the actual release later.
func RequestLeaseRelease(w http.ResponseWriter, r *http.Request) {
	key, err := v2contract.IdempotencyKey(r)
	if err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	if handler.DNSServices == nil || handler.DNSServices.DB == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "DHCP services are not initialized")
		return
	}
	db := handler.DNSServices.DB
	scope := "post-dhcp-lease-release-request"
	digest := requestDigest(r)
	if prior, err := findIdempotent(db, boundScope(r, scope), key, digest); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	} else if prior != nil {
		replayStoredJob(w, prior)
		return
	}

	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "lease id must be a UUID")
		return
	}
	var body struct {
		Reason          string `json:"reason"`
		ExpectedVersion string `json:"expectedVersion"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a JSON body is required")
		return
	}
	body.Reason = strings.TrimSpace(body.Reason)
	if body.Reason == "" || len(body.Reason) > 4096 {
		writeV2Error(w, http.StatusBadRequest, "reason must be 1-4096 characters")
		return
	}
	expected, err := strconv.ParseInt(body.ExpectedVersion, 10, 64)
	if err != nil || expected < 0 {
		writeV2Error(w, http.StatusBadRequest,
			"expectedVersion must be a non-negative decimal")
		return
	}
	var current int64
	var status string
	if err := db.QueryRow(`SELECT generation, status FROM dhcp_leases WHERE id = ?`, id).
		Scan(&current, &status); err == sql.ErrNoRows {
		writeV2Error(w, http.StatusNotFound, "lease not found")
		return
	} else if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading the lease failed")
		return
	}
	if current != expected {
		writeV2Error(w, http.StatusPreconditionFailed,
			"the lease changed since it was read")
		return
	}

	actor := rbac.GetUserID(r.Context())
	if actor == "" {
		actor = rbac.GetUsername(r.Context())
	}
	requestID := uuid.New().String()
	_, err = db.Exec(`INSERT INTO dhcp_lease_release_requests
		(id, lease_id, expected_version, reason, actor, state)
		VALUES (?, ?, ?, ?, ?, 'pending')`,
		requestID, id, expected, body.Reason, actor)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "recording the release request failed")
		return
	}
	now := time.Now().UTC().Format(time.RFC3339)
	job := Job{
		ID: uuid.New().String(), Status: "reconciling", RequestID: key,
		CreatedAt: now, UpdatedAt: now, CommitState: "unknown", Result: nil, Problem: nil,
	}
	if err := saveJob(db, &job, ""); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "recording the release job failed")
		return
	}
	payload, err := json.Marshal(job)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "encoding the release job failed")
		return
	}
	if err := saveIdempotent(db, boundScope(r, scope), key, digest,
		http.StatusAccepted, payload); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	w.Header().Set("Location", "/api/v2/jobs/"+job.ID)
	writeV2JSON(w, http.StatusAccepted, job)
}
