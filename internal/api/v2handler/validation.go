package v2handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/v2contract"
	"github.com/jincaiw/GoDDI/internal/configdraft"
)

// Validation is the v2 Validation object.
type Validation struct {
	ID           string   `json:"id"`
	DraftID      string   `json:"draftId"`
	DraftVersion string   `json:"draftVersion"`
	BaseRevision string   `json:"baseRevision"`
	ContentHash  string   `json:"contentHash"`
	Valid        bool     `json:"valid"`
	Errors       []string `json:"errors"`
	ExpiresAt    string   `json:"expiresAt"`
}

// v2Validation maps the internal record to the contract object. errors is a
// string in storage and an array on the wire: the contract requires an array,
// so a stored error string becomes one element rather than being emitted as a
// schema-invalid string.
func v2Validation(v *configdraft.Validation) Validation {
	errs := []string{}
	if strings.TrimSpace(v.Errors) != "" {
		errs = append(errs, v.Errors)
	}
	return Validation{
		ID: v.ID, DraftID: v.DraftID,
		DraftVersion: strconv.FormatInt(v.DraftVersion, 10),
		BaseRevision: strconv.FormatInt(v.BaseRevision, 10),
		ContentHash:  v.ContentHash, Valid: v.Valid, Errors: errs,
		ExpiresAt: v.ExpiresAt,
	}
}

type validateRequest struct {
	DraftID      string `json:"draftId"`
	DraftVersion string `json:"draftVersion"`
	ContentHash  string `json:"contentHash"`
}

// ValidateDraft handles POST /api/v2/config/validate.
//
// The named id, version and hash form an immutable cut. If the draft moved
// since the caller read it, validation is refused rather than applied to
// content nobody checked. Validation never changes the draft itself.
func ValidateDraft(w http.ResponseWriter, r *http.Request) {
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
	// A retry with the same key must return the same validation, not mint a
	// second credential for the same cut.
	scope := "post-config-validate"
	digest := requestDigest(r)

	var body validateRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a JSON body is required")
		return
	}
	// Validate the identifiers before touching the store.
	if body.DraftID == "" || func() bool { _, e := uuid.Parse(body.DraftID); return e != nil }() {
		writeV2Error(w, http.StatusBadRequest, "draftId must be a UUID")
		return
	}
	version, err := strconv.ParseInt(body.DraftVersion, 10, 64)
	if err != nil || version < 1 {
		writeV2Error(w, http.StatusBadRequest, "draftVersion must be a canonical positive decimal")
		return
	}
	hash := strings.ToLower(strings.TrimSpace(body.ContentHash))
	if len(hash) != 64 || strings.Trim(hash, "0123456789abcdef") != "" {
		writeV2Error(w, http.StatusBadRequest, "contentHash must be 64 lowercase hex characters")
		return
	}

	draft, err := svc.Get(body.DraftID)
	if err != nil {
		writeV2Error(w, http.StatusNotFound, "draft not found")
		return
	}
	if !allowDraft(w, r, draft, "write") {
		return
	}
	if prior, err := findIdempotent(svc.DB(), boundScope(r, scope), key, digest); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	} else if prior != nil {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Idempotency-Replayed", "true")
		w.WriteHeader(prior.Status)
		_, _ = w.Write(prior.Body)
		return
	}
	// Validation checks only the cut's identity here; the adapter's own
	// content rules would be an additional gate. Marking valid means the cut
	// is well-formed for publication, not that any referenced resource exists.
	v, err := svc.ValidateCut(body.DraftID, version, hash, true, "", "v2-client")
	if err != nil {
		if errors.Is(err, configdraft.ErrCutMoved) {
			writeV2Error(w, http.StatusConflict, err.Error())
			return
		}
		if errors.Is(err, configdraft.ErrNotFound) {
			writeV2Error(w, http.StatusNotFound, "draft not found")
			return
		}
		writeV2Error(w, http.StatusBadRequest, "validating the draft failed")
		return
	}
	payload, err := json.Marshal(v2Validation(v))
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "encoding the validation failed")
		return
	}
	if err := saveIdempotent(svc.DB(), boundScope(r, scope), key, digest, http.StatusOK, payload); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "recording the idempotency key failed")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(payload)
}
