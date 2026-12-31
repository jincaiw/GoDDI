package v2handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/jincaiw/GoDDI/internal/api/v2contract"
)

var (
	errDraftNotAChangeSet = errors.New("the draft's content is not a change set")
	errNoChangeToRemove   = errors.New("the draft has no change for that resource")
)

// DeleteInDraft removes a resource's pending change from a draft under CAS.
//
// The contract marks this family's DELETE as a draft mutation: it carries
// X-Draft-Id and X-Draft-If-Match and returns X-Draft-ETag. It therefore must
// not delete the live resource -- a change set records what an operator wants
// to publish, and deleting live data straight from a DELETE that the contract
// routes through the draft would skip validate and publish entirely.
//
// What it does instead is the exact inverse of the resource POST: it removes
// the element that POST appended. That is a well-defined edit of the draft, it
// leaves the live resource untouched, and it is the reading that does not
// invent a representation the contract does not define.
//
// It deliberately does not record a "deletion" change. A change set is an array
// of resource objects with no operation marker, so expressing a deletion would
// mean inventing one; publishing it would then be a guess about what configver
// should do with it. Removing the pending change is the conservative direction:
// nothing reaches the data plane, and no unpublished intent is silently dropped
// from view without the caller naming it.
func DeleteInDraft(w http.ResponseWriter, r *http.Request, resourceType, resourceID string) {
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
	// The draft must govern this resource type. The id is not compared to the
	// draft's resourceId for the same reason as in PatchDraft: a create appends
	// the object it built, whose id is the id the caller then addresses. What
	// prevents editing another resource's draft is that the change is located
	// by its own id below -- a draft with no change for this resource is
	// refused rather than answered with a success that removed nothing.
	if !allowDraft(w, r, d, "write") {
		return
	}
	if d.ResourceType != resourceType {
		writeV2Error(w, http.StatusBadRequest, "the draft belongs to a different resource type")
		return
	}
	remaining, err := removeChangeFor(d.Content, resourceID)
	if err != nil {
		writeV2Error(w, http.StatusBadRequest, err.Error())
		return
	}
	updated, err := svc.Update(ref.ID, ref.Version, remaining, "v2-client")
	if err != nil {
		writeV2Error(w, http.StatusPreconditionFailed,
			"the draft changed since it was read; re-read its ETag")
		return
	}
	w.Header().Set("X-Draft-ETag", updated.ETag())
	w.WriteHeader(http.StatusNoContent)
}

// removeChangeFor drops the element naming resourceID from a change set.
//
// An element without an id cannot be identified, so it is never removed: with a
// single anonymous element the choice would be a guess about which change the
// caller meant. A resource that has no change in this draft is reported as not
// found rather than answered with a success that removed nothing.
func removeChangeFor(content json.RawMessage, resourceID string) (json.RawMessage, error) {
	trimmed := strings.TrimSpace(string(content))
	if trimmed == "" || trimmed[0] != '[' {
		return nil, errDraftNotAChangeSet
	}
	var items []json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
		return nil, errDraftNotAChangeSet
	}
	idx := -1
	for i, raw := range items {
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			continue
		}
		if id, _ := obj["id"].(string); id != "" && id == resourceID {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil, errNoChangeToRemove
	}
	items = append(items[:idx], items[idx+1:]...)
	if items == nil {
		items = []json.RawMessage{}
	}
	return json.Marshal(items)
}

// The resource-specific DELETE wrappers all use the same draft-plane removal.
// They are declared draft-write in the frozen contract, so none of them may
// delete a live row; each removes the element a POST appended to the draft.
func DeleteDNSZone(w http.ResponseWriter, r *http.Request) {
	DeleteInDraft(w, r, "dns_zone", strings.TrimSpace(chiParam(r, "id")))
}

func DeleteDNSRecord(w http.ResponseWriter, r *http.Request) {
	DeleteInDraft(w, r, "dns_records", strings.TrimSpace(chiParam(r, "id")))
}

func DeleteDNSView(w http.ResponseWriter, r *http.Request) {
	DeleteInDraft(w, r, "dns_view", strings.TrimSpace(chiParam(r, "id")))
}

func DeleteDNSForwarder(w http.ResponseWriter, r *http.Request) {
	DeleteInDraft(w, r, "dns_forwarder", strings.TrimSpace(chiParam(r, "id")))
}

func DeleteDNSPolicy(w http.ResponseWriter, r *http.Request) {
	DeleteInDraft(w, r, "dns_policy", strings.TrimSpace(chiParam(r, "id")))
}

func DeleteDHCPScope(w http.ResponseWriter, r *http.Request) {
	DeleteInDraft(w, r, "dhcp_scope", strings.TrimSpace(chiParam(r, "id")))
}

func DeleteDHCPPool(w http.ResponseWriter, r *http.Request) {
	DeleteInDraft(w, r, "dhcp_pool", strings.TrimSpace(chiParam(r, "id")))
}

func DeleteDHCPReservation(w http.ResponseWriter, r *http.Request) {
	DeleteInDraft(w, r, "dhcp_reservation", strings.TrimSpace(chiParam(r, "id")))
}

func DeleteDHCPOption(w http.ResponseWriter, r *http.Request) {
	DeleteInDraft(w, r, "dhcp_option", strings.TrimSpace(chiParam(r, "id")))
}

func DeleteIPAMSubnet(w http.ResponseWriter, r *http.Request) {
	DeleteInDraft(w, r, "ipam_subnet", strings.TrimSpace(chiParam(r, "id")))
}

func DeleteIPAMAddress(w http.ResponseWriter, r *http.Request) {
	DeleteInDraft(w, r, "ipam_address", strings.TrimSpace(chiParam(r, "id")))
}
