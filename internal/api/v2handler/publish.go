package v2handler

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/v2contract"
	"github.com/jincaiw/GoDDI/internal/configdraft"
	"github.com/jincaiw/GoDDI/internal/configver"
)

// Job is the v2 Job object.
type Job struct {
	ID          string `json:"id"`
	Status      string `json:"status"`
	RequestID   string `json:"requestId"`
	CreatedAt   string `json:"createdAt"`
	UpdatedAt   string `json:"updatedAt"`
	Result      any    `json:"result"`
	Problem     any    `json:"problem"`
	CommitState string `json:"commitState"`
}

type publishRequest struct {
	DraftID          string `json:"draftId"`
	DraftVersion     string `json:"draftVersion"`
	ValidationID     string `json:"validationId"`
	ContentHash      string `json:"contentHash"`
	ExpectedRevision string `json:"expectedRevision"`
}

// currentRevision returns the highest applied revision of a resource, which is
// what the control plane is serving. A resource never published has revision 0.
func currentRevision(db *sql.DB, rt, rid string) (int64, error) {
	var rev int64
	err := db.QueryRow(`
		SELECT COALESCE(MAX(revision), 0) FROM config_revisions
		WHERE resource_type = ? AND resource_id = ? AND status = 'applied'`,
		rt, rid).Scan(&rev)
	return rev, err
}

// saveJob records a durably accepted publish command.
func saveJob(db *sql.DB, j *Job, revisionID string) error {
	var result, problem any
	if j.Result != nil {
		b, _ := json.Marshal(j.Result)
		result = string(b)
	}
	if j.Problem != nil {
		b, _ := json.Marshal(j.Problem)
		problem = string(b)
	}
	_, err := db.Exec(`
		INSERT INTO v2_jobs (job_id, request_id, status, commit_state, result, problem, revision_id, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		j.ID, j.RequestID, j.Status, j.CommitState, result, problem, revisionID, j.CreatedAt, j.UpdatedAt)
	return err
}

// PublishDraft handles POST /api/v2/config/publish.
//
// It returns 202, not 200: the revision was durably accepted, but the data
// plane has not necessarily applied it. The job's commitState is "unknown"
// until a node receipt arrives, and status is "pending" -- claiming success
// here would tell an operator the change is live when only the command was
// recorded.
func PublishDraft(w http.ResponseWriter, r *http.Request) {
	key, err := v2contract.IdempotencyKey(r)
	if err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	ds := draftService()
	vs := revisionService()
	if ds == nil || vs == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "configuration services are not available")
		return
	}
	db := ds.DB()

	// configver.Publish is itself keyed by this idempotency key, so a retry
	// cannot mint a second revision. The v2 layer must also replay the same job
	// though: otherwise a retry returns a different job id and the client
	// cannot tell it is the same command.
	scope := "post-config-publish"
	digest := requestDigest(r)

	var body publishRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a JSON body is required")
		return
	}
	draftID, e := uuid.Parse(body.DraftID)
	if e != nil {
		writeV2Error(w, http.StatusBadRequest, "draftId must be a UUID")
		return
	}
	validationID, e := uuid.Parse(body.ValidationID)
	if e != nil {
		writeV2Error(w, http.StatusBadRequest, "validationId must be a UUID")
		return
	}
	version, e := strconv.ParseInt(body.DraftVersion, 10, 64)
	if e != nil || version < 1 {
		writeV2Error(w, http.StatusBadRequest, "draftVersion must be a positive decimal")
		return
	}
	hash := strings.ToLower(strings.TrimSpace(body.ContentHash))
	if len(hash) != 64 || strings.Trim(hash, "0123456789abcdef") != "" {
		writeV2Error(w, http.StatusBadRequest, "contentHash must be 64 lowercase hex characters")
		return
	}
	expected, e := strconv.ParseInt(body.ExpectedRevision, 10, 64)
	if e != nil || expected < 0 {
		writeV2Error(w, http.StatusBadRequest, "expectedRevision must be a non-negative decimal")
		return
	}

	// Re-verify every field that could have moved since the operator looked.
	d, err := ds.Get(draftID.String())
	if err != nil {
		writeV2Error(w, http.StatusNotFound, "draft not found")
		return
	}
	if !allowDraft(w, r, d, "write") {
		return
	}
	if prior, err := findIdempotent(db, boundScope(r, scope), key, digest); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	} else if prior != nil {
		replayStoredJob(w, prior)
		return
	}
	active, err := currentRevision(db, d.ResourceType, d.ResourceID)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading the active revision failed")
		return
	}
	if _, err := ds.PublishCheck(draftID.String(), version,
		validationID.String(), hash, active, time.Now().UTC()); err != nil {
		switch {
		case errors.Is(err, configdraft.ErrVersionMismatch),
			errors.Is(err, configdraft.ErrContentMismatch),
			errors.Is(err, configdraft.ErrBaseMoved),
			errors.Is(err, configdraft.ErrValidationExpired),
			errors.Is(err, configdraft.ErrValidationRequired):
			writeV2Error(w, http.StatusConflict, err.Error())
		default:
			writeV2Error(w, http.StatusBadRequest, err.Error())
		}
		return
	}

	// The validation identifies the reviewed content. Lease and hold state
	// can change without moving the draft version, so check it again at publish.
	if d.ResourceType == "dhcp_scope" {
		impact, err := ds.ScopeImpactFor(r.Context(), liveLeaseDB(), d)
		if err != nil {
			writeV2Error(w, http.StatusServiceUnavailable, "scope impact unknown; verify the active lease store and address space")
			return
		}
		if impact.Blocked {
			writeV2Error(w, http.StatusConflict, "affected bindings, holds or reservations require review before publication")
			return
		}
	}
	// configver.Publish is keyed by the same idempotency key, so a retry cannot
	// produce a second revision.
	res, err := vs.Publish(configver.PublishRequest{
		ResourceType: configver.ResourceType(d.ResourceType), ResourceID: d.ResourceID,
		Content: d.Content, ExpectedRevision: expected, IdempotencyKey: key,
		Actor: "v2-client",
	})
	if err != nil {
		// configver distinguishes an optimistic revision race from reuse of
		// an idempotency key with different content. Both are 409, but the
		// contract requires the second to carry its own machine code so the
		// client knows to retry with a new key rather than re-read the base.
		var idemConflict *configver.IdempotencyConflictError
		if errors.As(err, &idemConflict) {
			v2contract.WriteProblem(w, v2contract.Problem{
				Type: "about:blank", Title: http.StatusText(http.StatusConflict),
				Status: http.StatusConflict, Code: "IDEMPOTENCY_CONFLICT",
				Detail: err.Error(),
			})
			return
		}
		var conflict *configver.ConflictError
		if errors.As(err, &conflict) {
			writeV2Error(w, http.StatusConflict, err.Error())
			return
		}
		writeV2Error(w, http.StatusBadRequest, fmt.Sprintf("publish failed: %v", err))
		return
	}

	// The revision is durably recorded, but no node has acknowledged it yet,
	// so the job stays pending with an unknown commit state.
	revisionID := ""
	if res.Revision != nil {
		revisionID = res.Revision.ID
		// Mark the draft as the audit record of this publish. From now on it
		// cannot be discarded, and its v2 view reports the revision it made.
		if err := ds.MarkPublished(draftID.String(), res.Revision.Revision); err != nil {
			writeV2Error(w, http.StatusInternalServerError, "recording the published revision failed")
			return
		}
	}
	now := time.Now().UTC().Format(time.RFC3339)
	j := &Job{
		ID: uuid.New().String(), Status: "reconciling", RequestID: key,
		CreatedAt: now, UpdatedAt: now, Result: nil, Problem: nil,
		CommitState: "unknown",
	}
	if err := saveJob(db, j, revisionID); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "recording the publish job failed")
		return
	}
	payload, e := json.Marshal(j)
	if e != nil {
		writeV2Error(w, http.StatusInternalServerError, "encoding the job failed")
		return
	}
	if e := saveIdempotent(db, boundScope(r, scope), key, digest, http.StatusAccepted, payload); e != nil {
		v2contract.WriteProblem(w, mustV2Problem(e))
		return
	}
	w.Header().Set("Location", "/api/v2/jobs/"+j.ID)
	writeV2JSON(w, http.StatusAccepted, j)
}
