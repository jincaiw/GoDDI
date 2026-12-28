package v2handler

import (
	"encoding/json"
	"net"
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/api/v2contract"
	"github.com/jincaiw/GoDDI/internal/dhcp/lease"
)

// DiagnoseDHCP handles POST /api/v2/dhcp/diagnose.
//
// It reports facts this server actually holds about a scope: its subnet, pool
// ranges, configured options and active lease count. The relay address is
// echoed as context only -- there is no trusted relay/option-82 source in the
// product, so the diagnostic never claims the relay was contacted, verified
// or that a client behind it can be served.
func DiagnoseDHCP(w http.ResponseWriter, r *http.Request) {
	key, err := v2contract.IdempotencyKey(r)
	if err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	if handler.DNSServices == nil || handler.DNSServices.DB == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "DHCP services are not initialized")
		return
	}
	db := handler.DNSServices.DB
	scope := "post-dhcp-diagnose"
	digest := requestDigest(r)
	if prior, err := findIdempotent(db, boundScope(r, scope), key, digest); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	} else if prior != nil {
		replayStoredMutation(w, prior)
		return
	}
	var body struct {
		ScopeID      string `json:"scopeId"`
		RelayAddress string `json:"relayAddress"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a JSON body is required")
		return
	}
	sid, err := uuid.Parse(body.ScopeID)
	if err != nil {
		writeV2Error(w, http.StatusBadRequest, "scopeId must be a UUID")
		return
	}
	if strings.TrimSpace(body.RelayAddress) == "" || len(body.RelayAddress) > 4096 {
		writeV2Error(w, http.StatusBadRequest, "relayAddress must be 1-4096 characters")
		return
	}
	// A relay address that is not an IP is reported as such rather than
	// silently accepted as a verified relay.
	relayIsIP := net.ParseIP(strings.TrimSpace(body.RelayAddress)) != nil

	var scopeName, subnet string
	var enabled int
	if err := db.QueryRow(`
		SELECT name, subnet, enabled FROM dhcp_scopes WHERE id = ?`, sid.String()).
		Scan(&scopeName, &subnet, &enabled); err != nil {
		writeV2Error(w, http.StatusBadRequest, "scopeId does not name an existing scope")
		return
	}
	var optionCount, leaseCount int
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM dhcp_options WHERE scope_id = ?`, sid.String()).
		Scan(&optionCount); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading option count failed")
		return
	}
	var countErr error
	if svc := handler.DHCPServices; svc != nil && svc.LeaseMgr != nil {
		_, n, err := svc.LeaseMgr.ListLeases(lease.LeaseFilter{Status: lease.LeaseStatusActive, ScopeID: sid.String(), PageSize: 1})
		leaseCount = int(n)
		countErr = err
	} else {
		countErr = db.QueryRow(`SELECT COUNT(*) FROM dhcp_leases WHERE scope_id = ? AND status = 'active'`, sid.String()).Scan(&leaseCount)
	}
	if countErr != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading lease count failed")
		return
	}
	details := []string{
		"scope " + scopeName + " subnet " + subnet,
		"scope enabled: " + strconv.FormatBool(enabled != 0),
		strconv.Itoa(optionCount) + " configured option(s)",
		strconv.Itoa(leaseCount) + " active lease(s)",
		"relay address recorded as " + body.RelayAddress,
	}
	if !relayIsIP {
		details = append(details, "relay address is not a literal IP; no relay reachability was checked")
	}
	details = append(details,
		"no relay, option-82 or VRF trust source exists in this build; nothing was verified about the relay")
	summary := "local DHCP facts for scope " + scopeName +
		" (" + strconv.Itoa(leaseCount) + " active lease(s)); relay not verified"
	payload, err := json.Marshal(struct {
		RequestID string   `json:"requestId"`
		Summary   string   `json:"summary"`
		Details   []string `json:"details"`
	}{RequestID: key, Summary: summary, Details: details})
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "encoding the diagnostic failed")
		return
	}
	if err := saveIdempotent(db, boundScope(r, scope), key, digest, http.StatusOK, payload); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(payload)
}
