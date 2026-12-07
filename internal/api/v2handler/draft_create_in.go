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
	svc := draftService()
	if svc == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "configuration drafts are not available")
		return
	}
	d, err := svc.Get(ref.ID)
	if err != nil {
		writeV2Error(w, http.StatusNotFound, "draft not found")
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
	items = append(items, obj)
	merged, err := json.Marshal(items)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "encoding the draft failed")
		return
	}
	updated, err := svc.Update(ref.ID, ref.Version, merged, "v2-client")
	if err != nil {
		writeV2Error(w, http.StatusPreconditionFailed,
			"the draft changed since it was read; re-read its ETag")
		return
	}
	w.Header().Set("X-Draft-ETag", updated.ETag())
	w.Header().Set("Location", "/api/v2/config/drafts/"+updated.ID)
	writeV2JSON(w, http.StatusCreated, obj)
}
