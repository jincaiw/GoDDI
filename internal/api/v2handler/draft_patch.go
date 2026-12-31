package v2handler

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/jincaiw/GoDDI/internal/api/v2contract"
	"github.com/jincaiw/GoDDI/internal/configdraft"
)

// mergePatch applies a JSON merge patch (RFC 7386): null removes a key, an
// object recurses, anything else replaces. The v2 contract uses exactly this
// semantics -- "null removes the optional field; omitted leaves unchanged".
func mergePatch(target json.RawMessage, patch json.RawMessage) (json.RawMessage, error) {
	var t, p any
	if len(target) == 0 {
		t = map[string]any{}
	} else if err := json.Unmarshal(target, &t); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(patch, &p); err != nil {
		return nil, err
	}
	merged := applyMerge(t, p)
	return json.Marshal(merged)
}

func applyMerge(target, patch any) any {
	pObj, ok := patch.(map[string]any)
	if !ok {
		// A scalar or array patch replaces the whole document.
		return patch
	}
	tObj, ok := target.(map[string]any)
	if !ok {
		tObj = map[string]any{}
	}
	for k, v := range pObj {
		if v == nil {
			delete(tObj, k)
			continue
		}
		if child, isObj := v.(map[string]any); isObj {
			if existing, has := tObj[k]; has {
				tObj[k] = applyMerge(existing, child)
			} else {
				tObj[k] = applyMerge(map[string]any{}, child)
			}
			continue
		}
		tObj[k] = v
	}
	return tObj
}

// patchDraftContent applies a merge patch to the element of a change set that
// describes resourceID.
//
// A draft's content is a change-set array: a resource POST appends an element
// and a PATCH edits one. Applying the merge patch to the array itself would
// replace the whole change set with the patched object, silently discarding
// every other change in the draft -- and leaving content whose shape no longer
// matches what CreateInDraft and configver's normaliseContent expect. The
// element is therefore located and patched, and the array is written back.
//
// A content shape that is neither an array nor an object is refused rather than
// guessed at.
func patchDraftContent(content json.RawMessage, resourceID string, patch json.RawMessage) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(content)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("the draft has no content to patch")
	}
	switch trimmed[0] {
	case '[':
		var items []json.RawMessage
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil, err
		}
		if len(items) == 0 {
			return nil, fmt.Errorf("the draft's change set is empty; there is no element to patch")
		}
		idx, err := changeSetElement(items, resourceID)
		if err != nil {
			return nil, err
		}
		merged, err := mergePatch(items[idx], patch)
		if err != nil {
			return nil, err
		}
		items[idx] = merged
		return json.Marshal(items)
	case '{':
		// An object draft is the legacy single-object shape. Patching it in
		// place is the only reading that preserves what it holds.
		return mergePatch(trimmed, patch)
	default:
		return nil, fmt.Errorf("the draft's content is not an object or a change set")
	}
}

// changeSetElement returns the index of the element a patch edits, matched by
// the element's own id.
//
// The match is by id rather than by position because a draft can hold several
// changes and editing the wrong one would silently rewrite a change the caller
// did not name. An element without an id is never chosen, and a change set with
// no matching element is refused rather than guessed at.
func changeSetElement(items []json.RawMessage, resourceID string) (int, error) {
	match := -1
	for i, raw := range items {
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			continue
		}
		if id, _ := obj["id"].(string); id != "" && id == resourceID {
			if match >= 0 {
				return -1, fmt.Errorf("the change set has more than one element for %s", resourceID)
			}
			match = i
		}
	}
	if match >= 0 {
		return match, nil
	}
	return -1, fmt.Errorf("the draft has no change for %s", resourceID)
}

// PatchDraft applies a merge patch to a draft under CAS.
//
// This is the write half of the contract's two-step model: a client creates a
// draft, then edits resources through this path with the draft id and the ETag
// it read. The version check is a real CAS, not a rebase: a stale token is
// refused so a change is never silently applied to content the caller did not
// see.
func PatchDraft(w http.ResponseWriter, r *http.Request, resourceType, resourceID string) {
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
	if !allowDraft(w, r, d, "write") {
		return
	}
	// The draft must govern this resource type. The id is not compared to the
	// draft's resourceId: a create appends the object it built, whose id is the
	// id the caller then addresses, so equality with the draft's original
	// resourceId would make every create-then-patch flow impossible. What
	// protects against editing another resource's draft is that the change is
	// located by its own id below -- a draft with no change for this resource is
	// refused rather than patched.
	if d.ResourceType != resourceType {
		writeV2Error(w, http.StatusBadRequest,
			"the draft belongs to a different resource type")
		return
	}
	// The CAS is checked before the body is interpreted. A token that names a
	// version this draft is no longer at describes an edit of content the
	// caller never saw, so the answer is 412 whatever the body says: validating
	// the patch first would report a content error for a request whose real
	// problem is that it is stale.
	if ref.Version != d.Version {
		writeV2Error(w, http.StatusPreconditionFailed,
			"the draft changed since it was read; re-read its ETag")
		return
	}
	var patch json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a JSON merge patch body is required")
		return
	}
	merged, err := patchDraftContent(d.Content, resourceID, patch)
	if err != nil {
		writeV2Error(w, http.StatusBadRequest, "the patch is not valid JSON")
		return
	}
	if !changeZonesAllowed(r, resourceType, merged, "write") {
		writeV2Error(w, http.StatusForbidden, "zone access denied")
		return
	}
	updated, err := svc.Update(ref.ID, ref.Version, merged, "v2-client")
	if err != nil {
		if errors.Is(err, configdraft.ErrVersionMismatch) {
			writeV2Error(w, http.StatusPreconditionFailed,
				"the draft changed since it was read; re-read its ETag")
			return
		}
		writeV2Error(w, http.StatusBadRequest, "updating the draft failed")
		return
	}
	// The contract's 200 schema for every PATCH is the resource itself, not the
	// draft: the body is the patched object and the draft version travels in
	// X-Draft-ETag. Returning the Draft here answered a question the caller did
	// not ask and made the response fail its own schema.
	patched, err := patchedResource(updated.Content, resourceID)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError,
			"the patched change is not readable")
		return
	}
	w.Header().Set("X-Draft-ETag", updated.ETag())
	writeV2JSON(w, http.StatusOK, patched)
}

// patchedResource extracts the element a patch just edited, so the response is
// the resource in the contract's shape rather than the enclosing change set.
func patchedResource(content json.RawMessage, resourceID string) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(content)
	if len(trimmed) > 0 && trimmed[0] == '[' {
		var items []json.RawMessage
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil, err
		}
		idx, err := changeSetElement(items, resourceID)
		if err != nil {
			return nil, err
		}
		return items[idx], nil
	}
	if len(trimmed) > 0 && trimmed[0] == '{' {
		return trimmed, nil
	}
	return nil, errDraftNotAChangeSet
}

// PatchDNSZone handles PATCH /api/v2/dns/zones/{id}.
func PatchDNSZone(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(chiParam(r, "id"))
	if id == "" {
		writeV2Error(w, http.StatusBadRequest, "zone id is required")
		return
	}
	PatchDraft(w, r, "dns_zone", id)
}

// PatchDHCPScope handles PATCH /api/v2/dhcp/scopes/{id}.
func PatchDHCPScope(w http.ResponseWriter, r *http.Request) {
	PatchDraft(w, r, "dhcp_scope", chiParam(r, "id"))
}

// PatchIPAMSubnet handles PATCH /api/v2/ipam/subnets/{id}.
func PatchIPAMSubnet(w http.ResponseWriter, r *http.Request) {
	PatchDraft(w, r, "ipam_subnet", chiParam(r, "id"))
}

// PatchDHCPReservation handles PATCH /api/v2/dhcp/reservations/{id}.
//
// There is no configver adapter for reservations yet, so such a draft can be
// edited but not published. Refusing at publish is correct: editing scratch
// content must not imply the change can reach the data plane.
func PatchDHCPReservation(w http.ResponseWriter, r *http.Request) {
	PatchDraft(w, r, "dhcp_reservation", chiParam(r, "id"))
}

// PatchIPAMAddress handles PATCH /api/v2/ipam/addresses/{id}.
func PatchIPAMAddress(w http.ResponseWriter, r *http.Request) {
	PatchDraft(w, r, "ipam_address", chiParam(r, "id"))
}

// The resource PATCH endpoints below are thin wrappers over PatchDraft. The
// draft CAS middleware validates X-Draft-Id and X-Draft-If-Match before they
// run, so a stale token is refused uniformly across every resource.

// PatchDNSRecord handles PATCH /api/v2/dns/records/{id}.
func PatchDNSRecord(w http.ResponseWriter, r *http.Request) {
	PatchDraft(w, r, "dns_records", chiParam(r, "id"))
}

// PatchDNSView handles PATCH /api/v2/dns/views/{id}.
func PatchDNSView(w http.ResponseWriter, r *http.Request) {
	PatchDraft(w, r, "dns_view", chiParam(r, "id"))
}

// PatchDNSForwarder handles PATCH /api/v2/dns/forwarders/{id}.
func PatchDNSForwarder(w http.ResponseWriter, r *http.Request) {
	PatchDraft(w, r, "dns_forwarder", chiParam(r, "id"))
}

// PatchDNSPolicy handles PATCH /api/v2/dns/policies/{id}.
func PatchDNSPolicy(w http.ResponseWriter, r *http.Request) {
	PatchDraft(w, r, "dns_policy", chiParam(r, "id"))
}

// PatchDHCPOption handles PATCH /api/v2/dhcp/options/{id}.
func PatchDHCPOption(w http.ResponseWriter, r *http.Request) {
	PatchDraft(w, r, "dhcp_option", chiParam(r, "id"))
}

// PatchDHCPPool handles PATCH /api/v2/dhcp/pools/{id}.
func PatchDHCPPool(w http.ResponseWriter, r *http.Request) {
	PatchDraft(w, r, "dhcp_pool", chiParam(r, "id"))
}

// PatchDNSResolver handles PATCH /api/v2/dns/resolver.
//
// Resolver settings are global, so the draft's resource id is "global". There
// is no configver resolver adapter yet, so such a draft can be edited but not
// published; refusing at publish is correct rather than writing settings the
// normal validation path never saw.
func PatchDNSResolver(w http.ResponseWriter, r *http.Request) {
	PatchDraft(w, r, "dns_resolver", "global")
}
