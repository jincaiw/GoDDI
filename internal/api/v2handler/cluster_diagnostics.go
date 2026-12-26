package v2handler

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/api/v2contract"
)

// DiagnoseCluster reports the local HA runtime. A peer cursor is the last
// value observed here, not a claim that the peer is currently reachable.
func DiagnoseCluster(w http.ResponseWriter, r *http.Request) {
	key, err := v2contract.IdempotencyKey(r)
	if err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	var body map[string]json.RawMessage
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if dec.Decode(&body) != nil || body == nil || len(body) != 0 || dec.Decode(new(any)) != io.EOF {
		writeV2Error(w, http.StatusBadRequest, "cluster diagnostics requires an empty JSON object")
		return
	}
	if handler.SystemServices == nil || handler.SystemServices.DB == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "system services are not initialized")
		return
	}
	db := handler.SystemServices.DB
	scope := boundScope(r, "post-cluster-diagnostics")
	digest := requestDigestWithBody(r, []byte("{}"))
	if prior, err := findIdempotent(db, scope, key, digest); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	} else if prior != nil {
		replayStoredMutation(w, prior)
		return
	}
	snapshot := handler.DHCPHASnapshot()
	state, ok := snapshot["state"].(string)
	if !ok || state == "" {
		writeV2Error(w, http.StatusServiceUnavailable, "HA state unavailable")
		return
	}
	details := []string{"Local DHCP HA snapshot only. Peer reachability was not probed."}
	for _, field := range []string{"ha_enabled", "configured_role", "role", "role_in_force", "redundant", "promising", "sequence", "acknowledged_sequence", "peer_applied_sequence", "peer_applied_facts_sequence", "applied_sequence"} {
		if value, ok := snapshot[field]; ok {
			details = append(details, fmt.Sprintf("%s=%v", field, value))
		}
	}
	payload, err := json.Marshal(map[string]any{"requestId": key, "summary": "DHCP HA state: " + state, "details": details})
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "encoding cluster diagnostics failed")
		return
	}
	if err := saveIdempotent(db, scope, key, digest, http.StatusOK, payload); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	// A concurrent request may have won the insert while the HA state changed.
	stored, err := findIdempotent(db, scope, key, digest)
	if err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	if stored == nil {
		writeV2Error(w, http.StatusInternalServerError, "missing diagnostic result")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(stored.Status)
	_, _ = w.Write(stored.Body)
}
