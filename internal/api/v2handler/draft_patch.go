package v2handler

import (
	"encoding/json"
	"errors"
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
	if d.ResourceType != resourceType || d.ResourceID != resourceID {
		writeV2Error(w, http.StatusBadRequest,
			"the draft belongs to a different resource")
		return
	}
	var patch json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a JSON merge patch body is required")
		return
	}
	merged, err := mergePatch(d.Content, patch)
	if err != nil {
		writeV2Error(w, http.StatusBadRequest, "the patch is not valid JSON")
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
	// The response is the draft's current content in the v2 resource shape.
	// The ETag names the new version for the next edit.
	w.Header().Set("X-Draft-ETag", updated.ETag())
	writeV2JSON(w, http.StatusOK, v2Draft(svc, updated))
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
