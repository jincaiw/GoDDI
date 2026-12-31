package v2handler

import (
	"encoding/json"
	"net/http"

	"github.com/jincaiw/GoDDI/internal/api/v2contract"
)

// CreateInDraft appends a new object to a draft's content array under CAS.
//
// The contract's resource POST is a draft mutation: it adds an element to the
// draft's change set and does not touch the data plane. A draft whose content
// is not an array is refused -- guessing a structure would silently put the
// new object somewhere the operator cannot see or review.
func CreateInDraft(w http.ResponseWriter, r *http.Request, resourceType string, build func() (map[string]any, error)) {
	ref, err := v2contract.ParseDraftRef(r)
	if err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	// The key names a command, not an attempt. SPEC §211 requires the stored
	// command to be looked up before the CAS is evaluated: a retry after a lost
	// response carries the CAS the caller read before the first attempt, so
	// checking the CAS first answers 412 for a request that already succeeded.
	// Replaying it here returns the object that was actually created.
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
	// The digest covers the canonical request plus the draft id and CAS, as
	// operation-rules.json's digestCovers requires. A key reused with a
	// different body, draft or CAS therefore conflicts instead of replaying.
	scope := "create-in-draft:" + resourceType

	d, err := svc.Get(ref.ID)
	if err != nil {
		writeV2Error(w, http.StatusNotFound, "draft not found")
		return
	}
	if !allowDraft(w, r, d, "write") {
		return
	}
	if d.ResourceType != resourceType {
		writeV2Error(w, http.StatusBadRequest, "the draft belongs to a different resource type")
		return
	}
	var items []any
	if err := json.Unmarshal(d.Content, &items); err != nil || items == nil {
		writeV2Error(w, http.StatusConflict,
			"this draft's content is not an array; it cannot hold a new element")
		return
	}
	obj, err := build()
	if err != nil {
		writeV2Error(w, http.StatusBadRequest, err.Error())
		return
	}
	objBody, err := json.Marshal(obj)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "encoding the object failed")
		return
	}
	digest, ok := r.Context().Value(draftDigestKey{}).(string)
	if !ok || digest == "" {
		// Direct handler calls have no middleware to capture the body first.
		// The built object is the only canonical form still available.
		digest = requestDigestWithBody(r, objBody, ref.ID, ref.ETag)
	}
	prior, err := findIdempotent(db, boundScope(r, scope), key, digest)
	if err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	if prior != nil {
		replayStoredMutation(w, prior)
		return
	}
	items = append(items, obj)
	merged, err := json.Marshal(items)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "encoding the draft failed")
		return
	}
	if !changeZonesAllowed(r, resourceType, merged, "write") {
		writeV2Error(w, http.StatusForbidden, "zone access denied")
		return
	}
	updated, err := svc.Update(ref.ID, ref.Version, merged, "v2-client")
	if err != nil {
		writeV2Error(w, http.StatusPreconditionFailed,
			"the draft changed since it was read; re-read its ETag")
		return
	}
	payload, err := json.Marshal(obj)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "encoding the created object failed")
		return
	}
	// Store the result before answering. A crash after the draft update but
	// before the response must still find the command on retry.
	if err := saveIdempotent(db, boundScope(r, scope), key, digest, http.StatusCreated, payload); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	w.Header().Set("X-Draft-ETag", updated.ETag())
	w.Header().Set("Location", "/api/v2/config/drafts/"+updated.ID)
	writeV2JSON(w, http.StatusCreated, obj)
}
