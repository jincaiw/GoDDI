package v2handler

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/dns/zone"
)

// A detail route answers one resource, not a list with one item. The contract's
// detail schemas are the bare object, so wrapping an item in {items,nextCursor}
// would fail the schema exactly as the v1 envelope does.

// GetZone handles GET /api/v2/dns/zones/{id}.
func GetZone(w http.ResponseWriter, r *http.Request) {
	if handler.DNSServices == nil || handler.DNSServices.DB == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "DNS services are not initialized")
		return
	}
	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "zone id must be a UUID")
		return
	}
	if !handler.ZoneAccess(r, id, "view") {
		writeV2Error(w, http.StatusForbidden, "zone access denied")
		return
	}
	var name, kind string
	var ttl, serial int
	err := handler.DNSServices.DB.QueryRow(`
		SELECT name, type, COALESCE(default_ttl,0), COALESCE(serial,0)
		FROM dns_zones WHERE id = ?`, id).Scan(&name, &kind, &ttl, &serial)
	if err != nil {
		writeV2Error(w, http.StatusNotFound, "zone not found")
		return
	}
	if ttl < 0 || ttl > 2147483647 {
		ttl = 0
	}
	writeV2JSON(w, http.StatusOK, Zone{
		Name: name, Kind: v2Kind(kind), DefaultTTL: ttl,
		ID: id, Revision: strconv.Itoa(serial),
	})
}

// GetRecord handles GET /api/v2/dns/records/{id}.
func GetRecord(w http.ResponseWriter, r *http.Request) {
	if handler.DNSServices == nil || handler.DNSServices.DB == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "DNS services are not initialized")
		return
	}
	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "record id must be a UUID")
		return
	}
	var zoneID, name, rtype, value string
	var ttl, priority, weight, port, flag int
	var tag string
	err := handler.DNSServices.DB.QueryRow(`
		SELECT zone_id, name, type, value, COALESCE(ttl,0),
		       COALESCE(priority,0), COALESCE(weight,0), COALESCE(port,0),
		       COALESCE(tag,''), COALESCE(flag,0)
		FROM dns_records WHERE id = ?`, id).Scan(
		&zoneID, &name, &rtype, &value, &ttl,
		&priority, &weight, &port, &tag, &flag)
	if err != nil {
		writeV2Error(w, http.StatusNotFound, "record not found")
		return
	}
	if !handler.ZoneAccess(r, zoneID, "view") {
		writeV2Error(w, http.StatusForbidden, "record access denied")
		return
	}
	rec := zoneRecordOf(zoneID, name, rtype, value, ttl, priority, weight, port, tag, flag)
	v2type, code := v2Rrtype(rtype)
	if ttl < 0 || ttl > 2147483647 {
		ttl = 0
	}
	writeV2JSON(w, http.StatusOK, Record{
		ZoneID: zoneID, Name: name, Rrtype: v2type, TTL: ttl,
		Rdata: v2Rdata(rec), ID: id, Revision: "0", RrtypeCode: code,
	})
}

// GetSubnet handles GET /api/v2/ipam/subnets/{id}.
func GetSubnet(w http.ResponseWriter, r *http.Request) {
	if handler.IPAMServices == nil || handler.IPAMServices.DB == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "IPAM services are not initialized")
		return
	}
	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "subnet id must be a UUID")
		return
	}
	var spaceID, name, cidr string
	var container int
	var revision int64
	err := handler.IPAMServices.DB.QueryRow(`
		SELECT space_id, name, cidr,
		       CASE WHEN kind = 'CONTAINER' THEN 1 ELSE 0 END,
		       COALESCE(topology_revision,0)
		FROM ipam_subnets WHERE id = ?`, id).
		Scan(&spaceID, &name, &cidr, &container, &revision)
	if err != nil {
		writeV2Error(w, http.StatusNotFound, "subnet not found")
		return
	}
	if _, err := uuid.Parse(spaceID); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "the stored subnet has no UUID spaceId")
		return
	}
	writeV2JSON(w, http.StatusOK, Subnet{
		SpaceID: spaceID, CIDR: cidr, Name: name,
		Container: container != 0, ID: id, Revision: strconv.FormatInt(revision, 10),
	})
}

// GetReservation handles GET /api/v2/dhcp/reservations/{id}.
func GetReservation(w http.ResponseWriter, r *http.Request) {
	if handler.DNSServices == nil || handler.DNSServices.DB == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "DHCP services are not initialized")
		return
	}
	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "reservation id must be a UUID")
		return
	}
	var scopeID, address, hostname, clientKey, identityType string
	err := handler.DNSServices.DB.QueryRow(`
		SELECT r.scope_id, r.ip_address, COALESCE(r.hostname,''),
		       COALESCE(i.client_key, r.mac_address), COALESCE(i.identity_type,'')
		FROM dhcp_reservations r
		LEFT JOIN dhcp_reservation_identity i ON i.reservation_id = r.id
		WHERE r.id = ?`, id).
		Scan(&scopeID, &address, &hostname, &clientKey, &identityType)
	if err != nil {
		writeV2Error(w, http.StatusNotFound, "reservation not found")
		return
	}
	if _, err := uuid.Parse(scopeID); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "the stored reservation has no UUID scopeId")
		return
	}
	writeV2JSON(w, http.StatusOK, Reservation{
		ScopeID: scopeID, ClientKey: clientKey, Address: address,
		Hostname: hostname, ID: id, Revision: "0", IdentityType: identityType,
	})
}

// GetForwarder handles GET /api/v2/dns/forwarders/{id}.
func GetForwarder(w http.ResponseWriter, r *http.Request) {
	if handler.DNSServices == nil || handler.DNSServices.DB == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "DNS services are not initialized")
		return
	}
	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "forwarder id must be a UUID")
		return
	}
	var name, protocol, address string
	err := handler.DNSServices.DB.QueryRow(`
		SELECT name, protocol, address FROM dns_forwarders WHERE id = ?`, id).
		Scan(&name, &protocol, &address)
	if err != nil {
		writeV2Error(w, http.StatusNotFound, "forwarder not found")
		return
	}
	writeV2JSON(w, http.StatusOK, Forwarder{
		Name: name, Suffix: "", Upstreams: []string{address},
		Transport: v2Transport(protocol), ID: id, Revision: "0",
	})
}

// chiParam reads a route parameter without coupling this package to chi.
func chiParam(r *http.Request, key string) string {
	return chi.URLParam(r, key)
}

// zoneRecordOf builds the small part of zone.Record the rdata renderer needs.
func zoneRecordOf(zoneID, name, rtype, value string, ttl, priority, weight, port int, tag string, flag int) zone.Record {
	return zone.Record{
		ZoneID: zoneID, Name: name, Type: rtype, Value: value, TTL: ttl,
		Priority: priority, Weight: weight, Port: port, Tag: tag, Flag: flag,
	}
}
