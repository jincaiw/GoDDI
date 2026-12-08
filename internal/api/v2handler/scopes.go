package v2handler

import (
	"encoding/json"
	"net/http"
	"net/netip"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/handler"
)

// DHCPScope is the v2 DhcpScopes object.
type DHCPScope struct {
	SubnetID         string   `json:"subnetId"`
	Name             string   `json:"name"`
	LeaseSeconds     int      `json:"leaseSeconds"`
	Enabled          bool     `json:"enabled"`
	RelayCidrs       []string `json:"relayCidrs,omitempty"`
	ID               string   `json:"id"`
	Revision         string   `json:"revision"`
	DirectInterfaces []string `json:"directInterfaces,omitempty"`
}

// DHCPScopeList is the GET /api/v2/dhcp/scopes response.
type DHCPScopeList struct {
	Items      []DHCPScope `json:"items"`
	NextCursor *string     `json:"nextCursor"`
}

// ListDHCPScopes handles GET /api/v2/dhcp/scopes.
func ListDHCPScopes(w http.ResponseWriter, r *http.Request) {
	if handler.DNSServices == nil || handler.DNSServices.DB == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "DHCP services are not initialized")
		return
	}
	db := handler.DNSServices.DB
	page, pageSize := responsePage(r)
	rows, err := db.Query(`
		SELECT id, name, subnet, COALESCE(lease_time, 0), COALESCE(enabled, 0),
		       COALESCE(interface, '')
		FROM dhcp_scopes ORDER BY name LIMIT ? OFFSET ?`,
		pageSize, (page-1)*pageSize)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "listing DHCP scopes failed")
		return
	}
	// Drain and close before any follow-up query: the store has one connection.
	type row struct {
		id, name, cidr, iface string
		lease                 int
		enabled               int
	}
	var staged []row
	for rows.Next() {
		var s row
		if err := rows.Scan(&s.id, &s.name, &s.cidr, &s.lease, &s.enabled, &s.iface); err != nil {
			rows.Close()
			writeV2Error(w, http.StatusInternalServerError, "reading a DHCP scope failed")
			return
		}
		staged = append(staged, s)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		writeV2Error(w, http.StatusInternalServerError, "reading DHCP scopes failed")
		return
	}
	rows.Close()

	items := make([]DHCPScope, 0, len(staged))
	for _, s := range staged {
		if _, err := uuid.Parse(s.id); err != nil {
			continue
		}
		var subnetID string
		if err := db.QueryRow(`
			SELECT id FROM ipam_subnets
			WHERE cidr = ? AND lifecycle_state = 'active' LIMIT 1`, s.cidr).Scan(&subnetID); err != nil {
			// No active subnet: the contract cannot represent this scope.
			continue
		}
		if _, err := uuid.Parse(subnetID); err != nil {
			continue
		}
		lease := s.lease
		if lease < 0 || int64(lease) > 4294967295 {
			lease = 0
		}
		scope := DHCPScope{
			SubnetID: subnetID, Name: s.name, LeaseSeconds: lease,
			Enabled: s.enabled != 0, ID: s.id, Revision: "0",
			RelayCidrs: []string{},
		}
		if s.iface != "" {
			scope.DirectInterfaces = []string{s.iface}
		}
		items = append(items, scope)
	}
	var next *string
	// Only pages whose entries were all representable are advanced; otherwise
	// a client following nextCursor could skip a scope it was meant to see.
	if len(items) == pageSize {
		c := strconv.Itoa(page + 1)
		next = &c
	}
	writeV2JSON(w, http.StatusOK, DHCPScopeList{Items: items, NextCursor: next})
}

// GetDHCPScope handles GET /api/v2/dhcp/scopes/{id}.
func GetDHCPScope(w http.ResponseWriter, r *http.Request) {
	if handler.DNSServices == nil || handler.DNSServices.DB == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "DHCP services are not initialized")
		return
	}
	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "scope id must be a UUID")
		return
	}
	db := handler.DNSServices.DB
	var name, cidr, iface string
	var lease, enabled int
	if err := db.QueryRow(`
		SELECT name, subnet, COALESCE(lease_time, 0), COALESCE(enabled, 0), COALESCE(interface, '')
		FROM dhcp_scopes WHERE id = ?`, id).
		Scan(&name, &cidr, &lease, &enabled, &iface); err != nil {
		writeV2Error(w, http.StatusNotFound, "DHCP scope not found")
		return
	}
	var subnetID string
	if err := db.QueryRow(`
		SELECT id FROM ipam_subnets
		WHERE cidr = ? AND lifecycle_state = 'active' LIMIT 1`, cidr).Scan(&subnetID); err != nil {
		writeV2Error(w, http.StatusInternalServerError,
			"the scope has no active IPAM subnet, which the contract requires")
		return
	}
	scope := DHCPScope{
		SubnetID: subnetID, Name: name, LeaseSeconds: lease,
		Enabled: enabled != 0, ID: id, Revision: "0", RelayCidrs: []string{},
	}
	if iface != "" {
		scope.DirectInterfaces = []string{iface}
	}
	writeV2JSON(w, http.StatusOK, scope)
}

// CreateDHCPScope handles POST /api/v2/dhcp/scopes.
//
// The scope is appended to a draft's change set; the live table is untouched
// until validate and publish. Numeric ranges and the ddnsMode enum are checked
// here so a draft cannot carry a scope the publish path would reject.
func CreateDHCPScope(w http.ResponseWriter, r *http.Request) {
	r = captureDraftDigest(r)
	var body struct {
		SubnetID          string   `json:"subnetId"`
		Name              string   `json:"name"`
		LeaseSeconds      int      `json:"leaseSeconds"`
		Enabled           bool     `json:"enabled"`
		RelayCidrs        []string `json:"relayCidrs"`
		DirectInterfaces  []string `json:"directInterfaces"`
		T1Seconds         int      `json:"t1Seconds"`
		T2Seconds         int      `json:"t2Seconds"`
		PreferredLifetime int      `json:"preferredLifetimeSeconds"`
		ServerIdentifier  string   `json:"serverIdentifier"`
		DDNSMode          string   `json:"ddnsMode"`
		DDNSZoneID        string   `json:"ddnsZoneId"`
		DDNSReverseZoneID string   `json:"ddnsReverseZoneId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a JSON body is required")
		return
	}
	sid, err := uuid.Parse(body.SubnetID)
	if err != nil {
		writeV2Error(w, http.StatusBadRequest, "subnetId must be a UUID")
		return
	}
	if strings.TrimSpace(body.Name) == "" || len(body.Name) > 4096 {
		writeV2Error(w, http.StatusBadRequest, "name must be 1-4096 characters")
		return
	}
	if body.LeaseSeconds < 300 || body.LeaseSeconds > 86400 {
		writeV2Error(w, http.StatusBadRequest, "leaseSeconds must be 300-86400")
		return
	}
	if len(body.RelayCidrs) > 1000 || len(body.DirectInterfaces) > 64 {
		writeV2Error(w, http.StatusBadRequest, "a list exceeds the contract max items")
		return
	}
	for _, c := range body.RelayCidrs {
		if _, err := netip.ParsePrefix(c); err != nil {
			writeV2Error(w, http.StatusBadRequest, "a relay CIDR is invalid")
			return
		}
	}
	for _, i := range body.DirectInterfaces {
		if len(i) < 1 || len(i) > 128 {
			writeV2Error(w, http.StatusBadRequest, "a direct interface is invalid")
			return
		}
	}
	if body.T1Seconds < 0 || body.T1Seconds > 86400 ||
		body.T2Seconds < 0 || body.T2Seconds > 86400 ||
		body.PreferredLifetime < 0 || body.PreferredLifetime > 86400 {
		writeV2Error(w, http.StatusBadRequest, "a timer is out of range")
		return
	}
	if len(body.ServerIdentifier) > 128 {
		writeV2Error(w, http.StatusBadRequest, "serverIdentifier is too long")
		return
	}
	if body.DDNSMode != "" {
		switch body.DDNSMode {
		case "disabled", "server", "negotiated":
		default:
			writeV2Error(w, http.StatusBadRequest, "ddnsMode is not a contract enum value")
			return
		}
	}
	obj := map[string]any{
		"id": uuid.New().String(), "subnetId": sid.String(), "name": body.Name,
		"leaseSeconds": body.LeaseSeconds, "enabled": body.Enabled, "revision": "1",
	}
	if len(body.RelayCidrs) > 0 {
		obj["relayCidrs"] = body.RelayCidrs
	}
	if len(body.DirectInterfaces) > 0 {
		obj["directInterfaces"] = body.DirectInterfaces
	}
	if body.T1Seconds > 0 {
		obj["t1Seconds"] = body.T1Seconds
	}
	if body.T2Seconds > 0 {
		obj["t2Seconds"] = body.T2Seconds
	}
	if body.PreferredLifetime > 0 {
		obj["preferredLifetimeSeconds"] = body.PreferredLifetime
	}
	if body.ServerIdentifier != "" {
		obj["serverIdentifier"] = body.ServerIdentifier
	}
	if body.DDNSMode != "" {
		obj["ddnsMode"] = body.DDNSMode
	}
	for _, pair := range []struct{ key, val string }{
		{"ddnsZoneId", body.DDNSZoneID},
		{"ddnsReverseZoneId", body.DDNSReverseZoneID},
	} {
		if pair.val != "" {
			v, err := uuid.Parse(pair.val)
			if err != nil {
				writeV2Error(w, http.StatusBadRequest, pair.key+" must be a UUID")
				return
			}
			obj[pair.key] = v.String()
		}
	}
	CreateInDraft(w, r, "dhcp_scope", func() (map[string]any, error) { return obj, nil })
}
