package v2handler

import (
	"net/http"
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
