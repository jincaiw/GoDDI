package v2handler

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/handler"
)

// DHCPLease is the v2 Lease object.
type DHCPLease struct {
	ID        string `json:"id"`
	ScopeID   string `json:"scopeId"`
	Address   string `json:"address"`
	ClientKey string `json:"clientKey,omitempty"`
	State     string `json:"state"`
	ExpiresAt string `json:"expiresAt"`
	Epoch     string `json:"epoch"`
	Version   string `json:"version"`
}

// DHCPLeaseList is the GET /api/v2/dhcp/leases response.
type DHCPLeaseList struct {
	Items      []DHCPLease `json:"items"`
	NextCursor *string     `json:"nextCursor"`
}

// v2LeaseState maps the stored status onto the contract enum. "conflict" has
// no contract value: it is not a stable visible state but a condition needing
// an operator decision, so such a row is left out rather than mislabelled.
func v2LeaseState(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "offered", "active", "expired", "released", "quarantine":
		return strings.ToLower(strings.TrimSpace(status))
	default:
		return ""
	}
}

// epochReader, when installed by the bootstrap, reports the HA owner epoch
// from the lease-plane store. Without it there is no honest epoch to report:
// the control-plane database has no dataplane_meta table, and reading a value
// from the wrong store would claim an epoch this node never held.
var epochReader func() int64

// SetEpochReader installs the epoch source for /api/v2/dhcp/leases.
func SetEpochReader(fn func() int64) { epochReader = fn }

// ListDHCPLeases handles GET /api/v2/dhcp/leases.
func ListDHCPLeases(w http.ResponseWriter, r *http.Request) {
	if handler.DNSServices == nil || handler.DNSServices.DB == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "DHCP services are not initialized")
		return
	}
	db := handler.DNSServices.DB
	var epoch string
	if epochReader != nil {
		epoch = strconv.FormatInt(epochReader(), 10)
	} else {
		writeV2Error(w, http.StatusServiceUnavailable,
			"the HA owner epoch is not available on this node")
		return
	}
	page, pageSize := responsePage(r)
	where := " WHERE 1=1"
	var args []any
	if sid := r.URL.Query().Get("scopeId"); sid != "" {
		where += " AND scope_id = ?"
		args = append(args, sid)
	}
	rows, err := db.Query(`
		SELECT id, scope_id, ip_address, COALESCE(mac_address, ''), status,
		       COALESCE(lease_end, ''), COALESCE(generation, 1)
		FROM dhcp_leases`+where+` ORDER BY ip_address, id LIMIT ? OFFSET ?`,
		append(args, pageSize, (page-1)*pageSize)...)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "listing DHCP leases failed")
		return
	}
	defer rows.Close()
	items := make([]DHCPLease, 0, pageSize)
	for rows.Next() {
		var l DHCPLease
		var status, end string
		var generation int64
		if err := rows.Scan(&l.ID, &l.ScopeID, &l.Address, &l.ClientKey,
			&status, &end, &generation); err != nil {
			writeV2Error(w, http.StatusInternalServerError, "reading a DHCP lease failed")
			return
		}
		if _, err := uuid.Parse(l.ID); err != nil {
			continue
		}
		if _, err := uuid.Parse(l.ScopeID); err != nil {
			continue
		}
		state := v2LeaseState(status)
		if state == "" {
			continue
		}
		l.State = state
		l.ExpiresAt = parseTimestamp(end)
		if l.ExpiresAt == "" {
			continue
		}
		l.Epoch = epoch
		l.Version = strconv.FormatInt(generation, 10)
		items = append(items, l)
	}
	if err := rows.Err(); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading DHCP leases failed")
		return
	}
	var next *string
	if len(items) == pageSize {
		c := strconv.Itoa(page + 1)
		next = &c
	}
	writeV2JSON(w, http.StatusOK, DHCPLeaseList{Items: items, NextCursor: next})
}

// GetDHCPLease handles GET /api/v2/dhcp/leases/{id}.
func GetDHCPLease(w http.ResponseWriter, r *http.Request) {
	if handler.DNSServices == nil || handler.DNSServices.DB == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "DHCP services are not initialized")
		return
	}
	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "lease id must be a UUID")
		return
	}
	if epochReader == nil {
		writeV2Error(w, http.StatusServiceUnavailable,
			"the HA owner epoch is not available on this node")
		return
	}
	var l DHCPLease
	var status, end string
	var generation int64
	if err := handler.DNSServices.DB.QueryRow(`
		SELECT id, scope_id, ip_address, COALESCE(mac_address, ''), status,
		       COALESCE(lease_end, ''), COALESCE(generation, 1)
		FROM dhcp_leases WHERE id = ?`, id).
		Scan(&l.ID, &l.ScopeID, &l.Address, &l.ClientKey, &status, &end, &generation); err != nil {
		writeV2Error(w, http.StatusNotFound, "DHCP lease not found")
		return
	}
	state := v2LeaseState(status)
	if state == "" {
		writeV2Error(w, http.StatusNotFound,
			"this lease is in a state the contract does not represent")
		return
	}
	l.State = state
	l.ExpiresAt = parseTimestamp(end)
	if l.ExpiresAt == "" {
		writeV2Error(w, http.StatusInternalServerError, "the lease has no readable expiry")
		return
	}
	l.Epoch = strconv.FormatInt(epochReader(), 10)
	l.Version = strconv.FormatInt(generation, 10)
	setResourceETag(w, l.Version)
	writeV2JSON(w, http.StatusOK, l)
}
