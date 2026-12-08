package v2handler

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/api/v2contract"
)

// DiagnoseDNS handles POST /api/v2/dns/diagnose.
//
// This is a local authoritative-data diagnostic: it reports what this server
// would answer from its own zones for a client in the given view. It does not
// query the network and does not claim to know what a remote resolver would
// return. The view is checked for existence, because a diagnostic against a
// view that does not exist would report a visibility result nobody has.
func DiagnoseDNS(w http.ResponseWriter, r *http.Request) {
	key, err := v2contract.IdempotencyKey(r)
	if err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	if handler.DNSServices == nil || handler.DNSServices.DB == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "DNS services are not initialized")
		return
	}
	db := handler.DNSServices.DB
	scope := "post-dns-diagnose"
	digest := requestDigest(r)
	if prior, err := findIdempotent(db, boundScope(r, scope), key, digest); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	} else if prior != nil {
		replayStoredMutation(w, prior)
		return
	}
	var body struct {
		Name   string `json:"name"`
		Rrtype string `json:"rrtype"`
		ViewID string `json:"viewId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a JSON body is required")
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" || len(name) > 4096 {
		writeV2Error(w, http.StatusBadRequest, "name must be 1-4096 characters")
		return
	}
	switch body.Rrtype {
	case "A", "AAAA", "PTR", "SOA", "NS", "CNAME", "MX", "TXT", "SRV", "CAA", "DS", "DNSKEY":
	default:
		writeV2Error(w, http.StatusBadRequest, "rrtype is not a contract enum value")
		return
	}
	vid, err := uuid.Parse(body.ViewID)
	if err != nil {
		writeV2Error(w, http.StatusBadRequest, "viewId must be a UUID")
		return
	}
	var viewName string
	if err := db.QueryRow(`SELECT name FROM dns_views WHERE id = ?`, vid.String()).
		Scan(&viewName); err != nil {
		writeV2Error(w, http.StatusBadRequest, "viewId does not name an existing view")
		return
	}

	// Count the local authoritative records visible in this view. A zone bound
	// to another view is excluded; global zones are included.
	fqdn := name
	if !strings.HasSuffix(fqdn, ".") {
		fqdn += "."
	}
	rows, err := db.Query(`
		SELECT r.name, r.value, r.ttl
		FROM dns_records r JOIN dns_zones z ON z.id = r.zone_id
		WHERE lower(r.name) = lower(?) AND upper(r.type) = upper(?)
		  AND r.enabled = 1
		  AND (z.view_id IS NULL OR z.view_id = ?)
		ORDER BY r.name, r.value`, fqdn, body.Rrtype, vid.String())
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading authoritative records failed")
		return
	}
	defer rows.Close()
	details := make([]string, 0, 16)
	for rows.Next() {
		var recName, value string
		var ttl int
		if err := rows.Scan(&recName, &value, &ttl); err != nil {
			writeV2Error(w, http.StatusInternalServerError, "reading an authoritative record failed")
			return
		}
		details = append(details, recName+" "+body.Rrtype+" "+strconv.Itoa(ttl)+" "+value)
	}
	if err := rows.Err(); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading authoritative records failed")
		return
	}
	summary := "view " + viewName + ": " + strconv.Itoa(len(details)) +
		" local authoritative " + body.Rrtype + " record(s) for " + fqdn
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
