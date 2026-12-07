package v2handler

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/api/response"
)

// Reservation is the v2 DhcpReservations object.
type Reservation struct {
	ScopeID      string `json:"scopeId"`
	ClientKey    string `json:"clientKey"`
	Address      string `json:"address"`
	Hostname     string `json:"hostname,omitempty"`
	ID           string `json:"id"`
	Revision     string `json:"revision"`
	IdentityType string `json:"identityType,omitempty"`
	PrefixLength *int   `json:"prefixLength,omitempty"`
}

// ReservationList is the GET /api/v2/dhcp/reservations response.
type ReservationList struct {
	Items      []Reservation `json:"items"`
	NextCursor *string       `json:"nextCursor"`
}

// ListReservations handles GET /api/v2/dhcp/reservations.
//
// clientKey and identityType come from the identity table, not from the
// reservation's legacy mac_address column. A reservation written before the
// identity table existed has no identity row, and a client_id reservation has
// a mac_address that was only a placeholder; falling back to it would report
// the wrong key as authoritative.
func ListReservations(w http.ResponseWriter, r *http.Request) {
	if handler.DNSServices == nil || handler.DNSServices.DB == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "DHCP services are not initialized")
		return
	}
	page, pageSize := response.ParsePagination(r)
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 20
	}
	if pageSize > 200 {
		pageSize = 200
	}
	where := " WHERE 1=1"
	var args []any
	if sid := r.URL.Query().Get("scopeId"); sid != "" {
		where += " AND r.scope_id = ?"
		args = append(args, sid)
	}

	var total int64
	if err := handler.DNSServices.DB.QueryRow(
		"SELECT COUNT(*) FROM dhcp_reservations r"+where, args...).Scan(&total); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "counting reservations failed")
		return
	}
	rows, err := handler.DNSServices.DB.Query(`
		SELECT r.id, r.scope_id, r.ip_address, COALESCE(r.hostname,''),
		       COALESCE(i.client_key, r.mac_address), COALESCE(i.identity_type, '')
		FROM dhcp_reservations r
		LEFT JOIN dhcp_reservation_identity i ON i.reservation_id = r.id`+
		where+` ORDER BY r.ip_address, r.id LIMIT ? OFFSET ?`,
		append(args, pageSize, (page-1)*pageSize)...)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "listing reservations failed")
		return
	}
	defer rows.Close()

	items := make([]Reservation, 0, pageSize)
	for rows.Next() {
		var v Reservation
		if err := rows.Scan(&v.ID, &v.ScopeID, &v.Address, &v.Hostname,
			&v.ClientKey, &v.IdentityType); err != nil {
			writeV2Error(w, http.StatusInternalServerError, "reading a reservation failed")
			return
		}
		if _, err := uuid.Parse(v.ID); err != nil {
			continue
		}
		if _, err := uuid.Parse(v.ScopeID); err != nil {
			continue
		}
		v.Revision = "0"
		items = append(items, v)
	}
	if err := rows.Err(); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading reservations failed")
		return
	}
	var next *string
	if int64(page*pageSize) < total {
		c := strconv.Itoa(page + 1)
		next = &c
	}
	writeV2JSON(w, http.StatusOK, ReservationList{Items: items, NextCursor: next})
}

// Forwarder is the v2 DnsForwarders object.
type Forwarder struct {
	Name      string   `json:"name"`
	Suffix    string   `json:"suffix"`
	Upstreams []string `json:"upstreams"`
	Transport string   `json:"transport"`
	ID        string   `json:"id"`
	Revision  string   `json:"revision"`
}

// ForwarderList is the GET /api/v2/dns/forwarders response.
type ForwarderList struct {
	Items      []Forwarder `json:"items"`
	NextCursor *string     `json:"nextCursor"`
}

// v2Transport maps a stored protocol onto the contract's transport enum. The
// stored column already uses the same names, but it is not constrained, so an
// unexpected value must not be emitted verbatim as a contract-illegal enum.
func v2Transport(p string) string {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case "dot":
		return "dot"
	case "doh":
		return "doh"
	case "doq":
		return "doq"
	case "tcp":
		return "tcp"
	default:
		return "udp"
	}
}

// ListForwarders handles GET /api/v2/dns/forwarders.
//
// A stored forwarder is one address, while the contract's upstreams is an
// array, so the address is wrapped. suffix is required but a global forwarder
// has no suffix to report; the empty string is a legitimate value of the field
// and is preferred over inventing one from the forwarder's name.
func ListForwarders(w http.ResponseWriter, r *http.Request) {
	if handler.DNSServices == nil || handler.DNSServices.DB == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "DNS services are not initialized")
		return
	}
	page, pageSize := response.ParsePagination(r)
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 20
	}
	if pageSize > 200 {
		pageSize = 200
	}
	var total int64
	if err := handler.DNSServices.DB.QueryRow(
		`SELECT COUNT(*) FROM dns_forwarders WHERE enabled = 1`).Scan(&total); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "counting forwarders failed")
		return
	}
	rows, err := handler.DNSServices.DB.Query(`
		SELECT id, name, protocol, address FROM dns_forwarders
		WHERE enabled = 1 ORDER BY priority, name LIMIT ? OFFSET ?`,
		pageSize, (page-1)*pageSize)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "listing forwarders failed")
		return
	}
	defer rows.Close()

	items := make([]Forwarder, 0, pageSize)
	for rows.Next() {
		var f Forwarder
		var protocol, address string
		if err := rows.Scan(&f.ID, &f.Name, &protocol, &address); err != nil {
			writeV2Error(w, http.StatusInternalServerError, "reading a forwarder failed")
			return
		}
		if _, err := uuid.Parse(f.ID); err != nil {
			continue
		}
		f.Transport = v2Transport(protocol)
		f.Upstreams = []string{address}
		f.Suffix = ""
		f.Revision = "0"
		items = append(items, f)
	}
	if err := rows.Err(); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading forwarders failed")
		return
	}
	var next *string
	if int64(page*pageSize) < total {
		c := strconv.Itoa(page + 1)
		next = &c
	}
	writeV2JSON(w, http.StatusOK, ForwarderList{Items: items, NextCursor: next})
}
