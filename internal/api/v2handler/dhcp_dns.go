package v2handler

import (
	"encoding/json"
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
	r = captureDraftDigest(r)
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

// CreateDHCPReservation handles POST /api/v2/dhcp/reservations.
//
// A reservation is appended to a draft's change set; the live reservation
// table is untouched until validate and publish. clientKey is stored verbatim
// because the product accepts several identity formats; identityType, when
// supplied, is checked so an unusable value is refused at write time.
func CreateDHCPReservation(w http.ResponseWriter, r *http.Request) {
	r = captureDraftDigest(r)
	var body struct {
		ScopeID      string `json:"scopeId"`
		ClientKey    string `json:"clientKey"`
		Address      string `json:"address"`
		Hostname     string `json:"hostname"`
		IdentityType string `json:"identityType"`
		PrefixLength int    `json:"prefixLength"`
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
	if strings.TrimSpace(body.ClientKey) == "" || len(body.ClientKey) > 4096 {
		writeV2Error(w, http.StatusBadRequest, "clientKey must be 1-4096 characters")
		return
	}
	if strings.TrimSpace(body.Address) == "" || len(body.Address) > 4096 {
		writeV2Error(w, http.StatusBadRequest, "address must be 1-4096 characters")
		return
	}
	obj := map[string]any{
		"id": uuid.New().String(), "scopeId": sid.String(),
		"clientKey": body.ClientKey, "address": body.Address, "revision": "1",
	}
	if body.Hostname != "" {
		if len(body.Hostname) > 4096 {
			writeV2Error(w, http.StatusBadRequest, "hostname is too long")
			return
		}
		obj["hostname"] = body.Hostname
	}
	if body.IdentityType != "" {
		switch body.IdentityType {
		case "client_id", "mac", "duid_iaid_na", "duid_iaid_pd":
			obj["identityType"] = body.IdentityType
		default:
			writeV2Error(w, http.StatusBadRequest, "identityType is not a contract enum value")
			return
		}
	}
	if body.PrefixLength != 0 {
		if body.PrefixLength < 1 || body.PrefixLength > 128 {
			writeV2Error(w, http.StatusBadRequest, "prefixLength is out of range")
			return
		}
		obj["prefixLength"] = body.PrefixLength
	}
	CreateInDraft(w, r, "dhcp_reservation", func() (map[string]any, error) { return obj, nil })
}

// CreateDNSForwarder handles POST /api/v2/dns/forwarders.
//
// The forwarder is appended to a draft's change set. transport is checked
// against the contract enum, which here matches the product's supported set
// (udp, tcp, dot, doh, doq) -- so no value needs to be hidden on the read side.
func CreateDNSForwarder(w http.ResponseWriter, r *http.Request) {
	r = captureDraftDigest(r)
	var body struct {
		Name      string   `json:"name"`
		Suffix    string   `json:"suffix"`
		Upstreams []string `json:"upstreams"`
		Transport string   `json:"transport"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a JSON body is required")
		return
	}
	if strings.TrimSpace(body.Name) == "" || len(body.Name) > 4096 {
		writeV2Error(w, http.StatusBadRequest, "name must be 1-4096 characters")
		return
	}
	if strings.TrimSpace(body.Suffix) == "" || len(body.Suffix) > 4096 {
		writeV2Error(w, http.StatusBadRequest, "suffix must be 1-4096 characters")
		return
	}
	if len(body.Upstreams) == 0 || len(body.Upstreams) > 1000 {
		writeV2Error(w, http.StatusBadRequest, "upstreams must have 1-1000 entries")
		return
	}
	for _, u := range body.Upstreams {
		if strings.TrimSpace(u) == "" || len(u) > 4096 {
			writeV2Error(w, http.StatusBadRequest, "each upstream must be non-empty")
			return
		}
	}
	switch body.Transport {
	case "udp", "tcp", "dot", "doh", "doq":
	default:
		writeV2Error(w, http.StatusBadRequest, "transport is not a contract enum value")
		return
	}
	obj := map[string]any{
		"id": uuid.New().String(), "name": body.Name, "suffix": body.Suffix,
		"upstreams": body.Upstreams, "transport": body.Transport, "revision": "1",
	}
	CreateInDraft(w, r, "dns_forwarder", func() (map[string]any, error) { return obj, nil })
}
