package v2handler

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/api/v2contract"
)

// CreateIPAMSubnetDDIDraft handles POST /api/v2/ipam/subnets/{id}/ddi-draft.
//
// It derives a DHCP scope from the subnet's real CIDR and usable host range,
// appends the result to a draft's change set, and returns a job. It does not
// activate the scope: the lease authority checks active/hold/quarantine state
// at publish, so an operator cannot bypass a lease constraint by drafting here.
func CreateIPAMSubnetDDIDraft(w http.ResponseWriter, r *http.Request) {
	key, err := v2contract.IdempotencyKey(r)
	if err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	if handler.IPAMServices == nil || handler.IPAMServices.SubnetMgr == nil ||
		handler.IPAMServices.DB == nil || draftService() == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "IPAM or draft services are not initialized")
		return
	}
	scope := "post-ipam-subnets-id-ddi-draft"
	digest := requestDigest(r)
	if prior, err := findIdempotent(handler.IPAMServices.DB, boundScope(r, scope), key, digest); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	} else if prior != nil {
		replayStoredJob(w, prior)
		return
	}
	subnetID := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(subnetID); err != nil {
		writeV2Error(w, http.StatusBadRequest, "subnet id must be a UUID")
		return
	}
	var body struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a JSON body is required")
		return
	}
	if strings.TrimSpace(body.Name) == "" || len(body.Name) > 4096 {
		writeV2Error(w, http.StatusBadRequest, "name must be 1-4096 characters")
		return
	}

	opts, err := handler.IPAMServices.SubnetMgr.GenerateDHCPScope(subnetID)
	if err != nil {
		writeV2Error(w, http.StatusConflict,
			"a scope could not be derived from this subnet: "+err.Error())
		return
	}

	// The CAS headers name an existing draft that must belong to this subnet.
	// A DDI draft must not be written into another subnet's draft.
	ref, err := v2contract.ParseDraftRef(r)
	if err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	ds := draftService()
	d, err := ds.Get(ref.ID)
	if err != nil {
		writeV2Error(w, http.StatusNotFound, "draft not found")
		return
	}
	if d.ResourceType != "ipam_subnet" || d.ResourceID != subnetID {
		writeV2Error(w, http.StatusBadRequest,
			"the draft belongs to a different subnet")
		return
	}
	var items []any
	if err := json.Unmarshal(d.Content, &items); err != nil || items == nil {
		writeV2Error(w, http.StatusConflict,
			"this draft's content is not an array; it cannot hold a generated scope")
		return
	}
	scopeObj := map[string]any{
		"id": uuid.New().String(), "name": body.Name,
		"subnet": opts.Subnet, "startIp": opts.StartIP, "endIp": opts.EndIP,
		"enabled": true, "revision": "1", "generatedFromSubnet": subnetID,
	}
	items = append(items, scopeObj)
	merged, err := json.Marshal(items)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "encoding the draft failed")
		return
	}
	updated, err := ds.Update(ref.ID, ref.Version, merged, "v2-client")
	if err != nil {
		writeV2Error(w, http.StatusPreconditionFailed,
			"the draft changed since it was read; re-read its ETag")
		return
	}

	// The draft write is durable, so the job is succeeded. The scope itself is
	// not live: commitState refers only to the draft write.
	now := time.Now().UTC().Format(time.RFC3339)
	job := Job{
		ID: uuid.New().String(), Status: "succeeded",
		RequestID: r.Header.Get("Idempotency-Key"),
		CreatedAt: now, UpdatedAt: now, CommitState: "committed",
		Result: map[string]any{
			"kind": "other", "resourceId": nil, "revision": nil, "artifactId": nil,
			"summary": "DHCP scope " + body.Name + " drafted from subnet " + subnetID +
				" (" + strconv.Itoa(len(opts.Subnet)) + " char CIDR); not published",
		},
		Problem: nil,
	}
	if err := saveJob(handler.IPAMServices.DB, &job, ""); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "recording the DDI draft job failed")
		return
	}
	payload, err := json.Marshal(job)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "encoding the job failed")
		return
	}
	if err := saveIdempotent(handler.IPAMServices.DB, boundScope(r, scope), key, digest,
		http.StatusAccepted, payload); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	w.Header().Set("X-Draft-ETag", updated.ETag())
	w.Header().Set("Location", "/api/v2/jobs/"+job.ID)
	writeV2JSON(w, http.StatusAccepted, job)
}
