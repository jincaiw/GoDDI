package v2handler

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/v2contract"
	"github.com/jincaiw/GoDDI/internal/configdraft"
	"github.com/jincaiw/GoDDI/internal/rbac"
)

// idempotentResult is a recorded response to a retried mutation.
type idempotentResult struct {
	Status  int
	Body    []byte
	Headers map[string]string
}

// boundScope namespaces an idempotency scope with the authenticated subject.
//
// SPEC §211 binds a key to the authenticated subject, the method and the
// canonical path. The method and path are already carried by the per-operation
// scope string; binding the subject here is what stops two operators from
// replaying each other's command results with the same key. A request with no
// subject (an unauthenticated preauth route) is kept in its own namespace
// rather than sharing one with every authenticated user.
func boundScope(r *http.Request, scope string) string {
	subject := rbac.GetUserID(r.Context())
	if subject == "" {
		subject = rbac.GetUsername(r.Context())
	}
	if subject == "" {
		return "anonymous:" + scope
	}
	return subject + ":" + scope
}

// findIdempotent reads a previous result for a key. A key that was never seen
// returns (nil, nil).

// draftDigestKey carries the canonical request digest captured before a
// handler decoded the body.
type draftDigestKey struct{}

// captureDraftDigest reads the request body, records a digest of what the
// client actually sent, and restores the body for the handler.
func captureDraftDigest(r *http.Request) *http.Request {
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(io.LimitReader(r.Body, 1<<20))
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	digest := requestDigestWithBody(r, body,
		r.Header.Get("X-Draft-Id"), r.Header.Get("X-Draft-If-Match"))
	return r.WithContext(context.WithValue(r.Context(), draftDigestKey{}, digest))
}

// requestDigest binds an idempotency key to the request it first saw. The
// contract's digestCovers include the canonical body and query; draft Cas and
// artifact digests are folded in by the caller when they apply. A byte-exact
// body is sufficient for JSON mutations here because canonical form differences
// that change meaning also change the bytes.
func requestDigest(r *http.Request, extra ...string) string {
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(io.LimitReader(r.Body, 1<<20))
		// Restore the body so the handler can still decode it.
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	return requestDigestWithBody(r, body, extra...)
}

// requestDigestWithBody computes the same digest from an explicit body. A
// resource-create handler decodes the body into a typed struct before it calls
// CreateInDraft, so by then r.Body is exhausted; hashing the stream would make
// every request with the same method, query and CAS share one digest and turn
// a different payload into a "successful replay". The built object is encoded
// canonically by encoding/json (map keys sorted), so it stands in for the
// canonical request body without another read.
func requestDigestWithBody(r *http.Request, body []byte, extra ...string) string {
	h := sha256.New()
	var query string
	if r.URL != nil {
		query = r.URL.RawQuery
	}
	_, _ = io.WriteString(h, r.Method+"\n"+query+"\n")
	_, _ = h.Write(body)
	for _, e := range extra {
		_, _ = io.WriteString(h, "\n"+e)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// idempotencyConflict is returned when a key is reused with a different
// request. It maps to the contract's 409 IDEMPOTENCY_CONFLICT.
func idempotencyConflict() error {
	return &v2contract.FieldError{
		Type: "about:blank", Status: http.StatusConflict,
		Code: "IDEMPOTENCY_CONFLICT", Field: "Idempotency-Key",
		Detail: "this key was already used with a different request",
	}
}

// findIdempotent looks up a prior result. When digest is non-empty and the
// stored record has a different digest, replay must be refused: returning the
// old answer would tell the client its new command succeeded when it did not.
// Old rows with a NULL digest are legacy and cannot be compared, so they are
// returned as ordinary replays rather than rejected on missing data.
func findIdempotent(db *sql.DB, scope, key, digest string) (*idempotentResult, error) {
	var status int
	var body []byte
	var stored sql.NullString
	err := db.QueryRow(
		`SELECT status, response, request_digest FROM v2_idempotency WHERE scope = ? AND key = ?`,
		scope, key).Scan(&status, &body, &stored)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if digest != "" && stored.Valid && stored.String != digest {
		return nil, idempotencyConflict()
	}
	return &idempotentResult{Status: status, Body: body}, nil
}

// saveIdempotent records a result. A concurrent retry that saved first keeps
// its result: the INSERT is a no-op on conflict, so both callers return the
// same answer and the command ran once.
func saveIdempotent(db *sql.DB, scope, key, digest string, status int, body []byte) error {
	_, err := db.Exec(`
		INSERT INTO v2_idempotency (scope, key, status, response, request_digest)
		VALUES (?, ?, ?, ?, ?) ON CONFLICT(scope, key) DO NOTHING`,
		scope, key, status, body, digest)
	return err
}

// createDraftRequest is the POST /config/drafts body.
type createDraftRequest struct {
	BaseRevision string `json:"baseRevision"`
	Label        string `json:"label"`
}

// CreateDraft handles POST /config/drafts.
//
// The idempotency key is the contract's retry guard: a client that reuses the
// same key with the same input gets the same draft back, never a second one.
// The key is stored before the response is written, so a retry after a crash
// still finds it.
func CreateDraft(w http.ResponseWriter, r *http.Request) {
	key, err := v2contract.IdempotencyKey(r)
	if err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	svc := draftService()
	if svc == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "configuration drafts are not available")
		return
	}
	db := controlDBForDrafts()
	if db == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "the control-plane store is not available")
		return
	}
	rt := strings.TrimSpace(r.URL.Query().Get("resourceType"))
	rid := strings.TrimSpace(r.URL.Query().Get("resourceId"))
	if rt == "" || rid == "" {
		writeV2Error(w, http.StatusBadRequest, "resourceType and resourceId are required")
		return
	}

	if !allowResource(w, r, rt, rid, "write") {
		return
	}
	scope := "post-config-drafts"
	digest := requestDigest(r)
	if prior, err := findIdempotent(db, boundScope(r, scope), key, digest); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	} else if prior != nil {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Idempotency-Replayed", "true")
		w.WriteHeader(prior.Status)
		_, _ = w.Write(prior.Body)
		return
	}

	var body createDraftRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a JSON body with baseRevision and label is required")
		return
	}
	base, err := strconv.ParseInt(strings.TrimSpace(body.BaseRevision), 10, 64)
	if err != nil || base < 0 {
		writeV2Error(w, http.StatusBadRequest, "baseRevision must be a canonical non-negative decimal")
		return
	}
	if strings.TrimSpace(body.Label) == "" || len(body.Label) > 128 {
		writeV2Error(w, http.StatusBadRequest, "label must be 1-128 characters")
		return
	}
	// A draft starts as an empty change set. It must be an array: every draft
	// mutation appends an element to it, and CreateInDraft refuses content it
	// cannot append to. Creating an object here made a draft that no resource
	// edit could ever fill.
	d, err := svc.Create(rt, rid, base, json.RawMessage(`[]`), body.Label)
	if err != nil {
		writeV2Error(w, http.StatusBadRequest, fmt.Sprintf("creating the draft failed: %v", err))
		return
	}
	payload, err := json.Marshal(v2Draft(svc, d))
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "encoding the draft failed")
		return
	}
	if err := saveIdempotent(db, boundScope(r, scope), key, digest, http.StatusCreated, payload); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "recording the idempotency key failed")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Draft-ETag", d.ETag())
	w.Header().Set("Location", "/api/v2/config/drafts/"+d.ID)
	w.WriteHeader(http.StatusCreated)
	_, _ = w.Write(payload)
}

// mustV2Problem converts a contract field error to a wire problem.
func mustV2Problem(err error) v2contract.Problem {
	var fe *v2contract.FieldError
	if errors.As(err, &fe) {
		return fe.Problem()
	}
	return v2contract.Problem{
		Type: "about:blank", Status: http.StatusInternalServerError,
		Title: http.StatusText(http.StatusInternalServerError),
		Code:  "INTERNAL_ERROR", RequestID: "",
	}
}

// controlDBForDrafts returns the control-plane DB the draft service uses.
func controlDBForDrafts() *sql.DB {
	if svc := draftService(); svc != nil {
		return svc.DB()
	}
	return nil
}

// DeleteDraft handles DELETE /api/v2/config/drafts/{id}.
//
// A published draft is an audit record, not scratch work, and is refused with
// a conflict: deleting it would erase the link to the revision it produced.
func DeleteDraft(w http.ResponseWriter, r *http.Request) {
	svc := draftService()
	if svc == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "configuration drafts are not available")
		return
	}
	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "draft id must be a UUID")
		return
	}
	// The contract requires X-Draft-If-Match on this operation. Discarding a
	// draft is unconditional otherwise: two operators looking at the same draft
	// could both delete it, and one would silently discard the other's
	// unsaved work. The CAS makes the discard name the version it saw.
	etag := strings.TrimSpace(r.Header.Get("X-Draft-If-Match"))
	if etag == "" {
		writeV2Error(w, http.StatusPreconditionRequired,
			"discarding a draft must carry the version it was read at")
		return
	}
	d, err := svc.Get(id)
	if err != nil {
		writeV2Error(w, http.StatusNotFound, "draft not found")
		return
	}
	if !allowDraft(w, r, d, "write") {
		return
	}
	if etag != d.ETag() {
		writeV2Error(w, http.StatusPreconditionFailed,
			"the draft changed since it was read; re-read its ETag")
		return
	}
	if err := svc.Delete(id); err != nil {
		if errors.Is(err, configdraft.ErrAlreadyPublished) {
			writeV2Error(w, http.StatusConflict, err.Error())
			return
		}
		if errors.Is(err, configdraft.ErrNotFound) {
			writeV2Error(w, http.StatusNotFound, "draft not found")
			return
		}
		writeV2Error(w, http.StatusInternalServerError, "discarding the draft failed")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type rollbackRequest struct {
	RevisionID       string `json:"revisionId"`
	ExpectedRevision string `json:"expectedRevision"`
	Reason           string `json:"reason"`
}

// RollbackConfig handles POST /api/v2/config/rollback.
//
// A rollback only creates a draft from historical content; it never activates
// anything. The restored content must go through validate and publish like any
// other change, so an operator who rolls back in a hurry cannot skip the gates
// the publish path exists to provide.
func RollbackConfig(w http.ResponseWriter, r *http.Request) {
	key, err := v2contract.IdempotencyKey(r)
	if err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	vs := revisionService()
	ds := draftService()
	if vs == nil || ds == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "configuration services are not available")
		return
	}
	db := controlDBForDrafts()
	if db == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "the control-plane store is not available")
		return
	}
	// A rollback creates a draft. A retry of the same command must return that
	// same draft, not mint a second one: the key names the command, and
	// re-running it would leave two identical drafts waiting for review.
	scope := "post-config-rollback"
	digest := requestDigest(r)

	var body rollbackRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a JSON body is required")
		return
	}
	rid, err := uuid.Parse(body.RevisionID)
	if err != nil {
		writeV2Error(w, http.StatusBadRequest, "revisionId must be a UUID")
		return
	}
	expected, err := strconv.ParseInt(body.ExpectedRevision, 10, 64)
	if err != nil || expected < 0 {
		writeV2Error(w, http.StatusBadRequest, "expectedRevision must be a non-negative decimal")
		return
	}
	if strings.TrimSpace(body.Reason) == "" || len(body.Reason) > 1024 {
		writeV2Error(w, http.StatusBadRequest, "reason must be 1-1024 characters")
		return
	}
	target, err := vs.Get(rid.String())
	if err != nil {
		writeV2Error(w, http.StatusNotFound, "revision not found")
		return
	}
	if !allowResource(w, r, string(target.ResourceType), target.ResourceID, "write") {
		return
	}
	if prior, err := findIdempotent(db, boundScope(r, scope), key, digest); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	} else if prior != nil {
		replayStoredMutation(w, prior)
		return
	}
	draftID, err := vs.RollbackToDraft(configverRollbackReq(target, expected, body.Reason))
	if err != nil {
		writeV2Error(w, http.StatusConflict, err.Error())
		return
	}
	d, err := ds.Get(draftID)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "the rollback draft was not readable")
		return
	}
	payload, err := json.Marshal(v2Draft(ds, d))
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "encoding the draft failed")
		return
	}
	if err := saveIdempotent(db, boundScope(r, scope), key, digest, http.StatusCreated, payload); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	w.Header().Set("X-Draft-ETag", d.ETag())
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_, _ = w.Write(payload)
}

// replayStoredJob writes a cached successful mutation response. The Location
// header is rebuilt from the job id in the body rather than stored separately,
// so a replay gives the client the same polling URL as the first response.
// Headers that describe the transport (Content-Length, Connection) are left to
// net/http to set for this response.
func replayStoredJob(w http.ResponseWriter, prior *idempotentResult) {
	var body struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(prior.Body, &body)
	if body.ID != "" {
		w.Header().Set("Location", "/api/v2/jobs/"+body.ID)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Idempotency-Replayed", "true")
	w.WriteHeader(prior.Status)
	_, _ = w.Write(prior.Body)
}

// replayStoredMutation writes a cached successful response that has no job
// Location to rebuild. Used by object-creating mutations such as security user
// and role creation, whose 201 body is the object itself.
func replayStoredMutation(w http.ResponseWriter, prior *idempotentResult) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Idempotency-Replayed", "true")
	w.WriteHeader(prior.Status)
	_, _ = w.Write(prior.Body)
}
