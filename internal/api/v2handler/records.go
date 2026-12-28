package v2handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/miekg/dns"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/dns/zone"
)

// Record is the v2 DnsRecords object. The contract's additionalProperties is
// false, so rrtypeCode is emitted only when rrtype is OTHER.
type Record struct {
	ZoneID     string `json:"zoneId"`
	Name       string `json:"name"`
	Rrtype     string `json:"rrtype"`
	TTL        int    `json:"ttl"`
	Rdata      string `json:"rdata"`
	ID         string `json:"id"`
	Revision   string `json:"revision"`
	RrtypeCode *int   `json:"rrtypeCode,omitempty"`
}

// RecordList is the GET /api/v2/dns/records response.
type RecordList struct {
	Items      []Record `json:"items"`
	NextCursor *string  `json:"nextCursor"`
}

// v2Rrtype maps a stored type onto the contract's rrtype enum. A type the enum
// does not name is reported as OTHER with its RFC 1035 code, which is the
// contract's escape hatch for types it does not enumerate.
func v2Rrtype(t string) (string, *int) {
	upper := strings.ToUpper(strings.TrimSpace(t))
	if _, ok := dns.StringToType[upper]; ok {
		// The contract enumerates the common types; check against its own set
		// rather than dns.StringToType, which includes meta types it forbids.
		if v2NamedRrtype[upper] {
			return upper, nil
		}
	}
	if code, ok := dns.StringToType[upper]; ok && code >= 1 && code <= 65534 {
		c := int(code)
		return "OTHER", &c
	}
	// An unknown type has no RFC code to report. It cannot be mapped to a
	// contract-legal rrtype, so it is reported as OTHER with code 0 omitted,
	// which the caller must treat as unmappable rather than as a valid record.
	return "OTHER", nil
}

// namedRRCode lists RR codes the contract either names explicitly or treats
// as meta/QTYPE ranges. OTHER is the escape hatch for genuinely unknown real
// types, not a way to bypass those enumerations.
func namedRRCode(code int) bool {
	switch code {
	case 1, 2, 5, 6, 12, 15, 16, 28, 33, 35, 39, 43, 44, 46, 47, 48,
		50, 51, 52, 64, 65, 99, 256, 257, 41, 249, 250, 251, 252, 253, 254, 255:
		return true
	}
	return false
}

var v2NamedRrtype = map[string]bool{
	"A": true, "AAAA": true, "PTR": true, "SOA": true, "NS": true,
	"CNAME": true, "MX": true, "TXT": true, "SRV": true, "CAA": true,
	"DS": true, "DNSKEY": true, "DNAME": true, "NAPTR": true, "TLSA": true,
	"SSHFP": true, "SVCB": true, "HTTPS": true, "RRSIG": true, "NSEC": true,
	"NSEC3": true, "NSEC3PARAM": true, "URI": true, "SPF": true,
}

// v2Rdata renders the presentation form of an RR from the stored columns.
//
// For MX, SRV and CAA the preference, weight, port, flag and tag live in their
// own columns; value holds only the target. Emitting value alone would produce
// an rdata that drops the fields a resolver actually uses.
func v2Rdata(r zone.Record) string {
	v := strings.TrimSpace(r.Value)
	switch strings.ToUpper(r.Type) {
	case "MX":
		if v == "" {
			return ""
		}
		return fmt.Sprintf("%d %s", r.Priority, v)
	case "SRV":
		if v == "" {
			return ""
		}
		return fmt.Sprintf("%d %d %d %s", r.Priority, r.Weight, r.Port, v)
	case "CAA":
		if v == "" {
			return ""
		}
		return fmt.Sprintf("%d %s %s", r.Flag, r.Tag, v)
	default:
		return v
	}
}

// ListRecords handles GET /api/v2/dns/records.
func ListRecords(w http.ResponseWriter, r *http.Request) {
	r = captureDraftDigest(r)
	if handler.DNSServices == nil || handler.DNSServices.DB == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "DNS services are not initialized")
		return
	}
	page, pageSize := responsePage(r)
	filter := zone.RecordFilter{Viewer: handler.ZoneSubject(r),
		Page: page, PageSize: pageSize,
		ZoneID: r.URL.Query().Get("zoneId"),
		Name:   r.URL.Query().Get("name"),
		Type:   r.URL.Query().Get("type"),
	}
	mgr := zone.NewRecordManager(
		handler.DNSServices.DB, handler.DNSServices.ZoneStore,
		zone.NewZoneManager(handler.DNSServices.DB, handler.DNSServices.ZoneStore))
	records, total, err := mgr.ListRecords(filter)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "listing records failed")
		return
	}
	items := make([]Record, 0, len(records))
	for _, rr := range records {
		rrtype, code := v2Rrtype(rr.Type)
		ttl := rr.TTL
		if ttl < 0 || ttl > 2147483647 {
			ttl = 0
		}
		items = append(items, Record{
			ZoneID: rr.ZoneID, Name: rr.Name, Rrtype: rrtype,
			TTL: ttl, Rdata: v2Rdata(rr), ID: rr.ID,
			// A stored record has no independent version field. Its revision is
			// the zero value, which the contract permits as a legitimate value
			// for an entity that has never been revisioned.
			Revision: "0", RrtypeCode: code,
		})
	}
	var next *string
	if int64(page*pageSize) < total {
		c := strconv.Itoa(page + 1)
		next = &c
	}
	writeV2JSON(w, http.StatusOK, RecordList{Items: items, NextCursor: next})
}

// CreateDNSRecord handles POST /api/v2/dns/records.
//
// The record is appended to a draft's change set; the live dns_records table
// is untouched until validate and publish. The rrtype set is the contract's,
// which is broader than the product's codec; a type the product cannot store
// is refused at write time rather than silently accepted and then hidden.
func CreateDNSRecord(w http.ResponseWriter, r *http.Request) {
	r = captureDraftDigest(r)
	db := handler.DNSServices.DB
	if handler.DNSServices == nil || db == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "DNS services are not initialized")
		return
	}
	var body struct {
		ZoneID     string `json:"zoneId"`
		Name       string `json:"name"`
		Rrtype     string `json:"rrtype"`
		TTL        int    `json:"ttl"`
		Rdata      string `json:"rdata"`
		RrtypeCode int    `json:"rrtypeCode"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a JSON body is required")
		return
	}
	zid, err := uuid.Parse(body.ZoneID)
	if err != nil {
		writeV2Error(w, http.StatusBadRequest, "zoneId must be a UUID")
		return
	}
	if !handler.ZoneAccess(r, zid.String(), "modify") {
		writeV2Error(w, http.StatusForbidden, "zone access denied")
		return
	}
	var zoneExists int
	if err := db.QueryRow(`SELECT COUNT(*) FROM dns_zones WHERE id = ?`, zid.String()).
		Scan(&zoneExists); err != nil || zoneExists == 0 {
		writeV2Error(w, http.StatusBadRequest, "zoneId does not name an existing zone")
		return
	}
	if strings.TrimSpace(body.Name) == "" || len(body.Name) > 4096 {
		writeV2Error(w, http.StatusBadRequest, "name must be 1-4096 characters")
		return
	}
	if body.TTL < 0 || body.TTL > 2147483647 {
		writeV2Error(w, http.StatusBadRequest, "ttl is out of range")
		return
	}
	if strings.TrimSpace(body.Rdata) == "" || len(body.Rdata) > 4096 {
		writeV2Error(w, http.StatusBadRequest, "rdata must be 1-4096 characters")
		return
	}
	allowed := map[string]bool{
		"A": true, "AAAA": true, "PTR": true, "SOA": true, "NS": true,
		"CNAME": true, "MX": true, "TXT": true, "SRV": true, "CAA": true,
		"DS": true, "DNSKEY": true, "DNAME": true, "NAPTR": true, "TLSA": true,
		"SSHFP": true, "SVCB": true, "HTTPS": true, "RRSIG": true, "NSEC": true,
		"NSEC3": true, "NSEC3PARAM": true, "URI": true, "SPF": true,
		"OTHER": true,
	}
	if !allowed[body.Rrtype] {
		writeV2Error(w, http.StatusBadRequest, "rrtype is not a contract enum value")
		return
	}
	// The contract's conditional forbids rrtypeCode on a named type. Ignoring
	// it would silently accept a field the schema rejects and hide a caller's
	// mistaken RR code. For OTHER, the code must be a real, non-meta type the
	// contract has not already named; RFC3597's \# prefix carries its wire
	// data in rdata.
	if body.Rrtype != "OTHER" && body.RrtypeCode != 0 {
		writeV2Error(w, http.StatusBadRequest,
			"rrtypeCode is only valid when rrtype is OTHER")
		return
	}
	if body.Rrtype == "OTHER" {
		if body.RrtypeCode < 1 || body.RrtypeCode > 65534 {
			writeV2Error(w, http.StatusBadRequest,
				"OTHER requires rrtypeCode 1-65534")
			return
		}
		if namedRRCode(body.RrtypeCode) {
			writeV2Error(w, http.StatusBadRequest,
				"OTHER must not reuse a named or meta RR code")
			return
		}
		if !strings.HasPrefix(strings.TrimSpace(body.Rdata), `\#`) {
			writeV2Error(w, http.StatusBadRequest,
				"OTHER requires RFC3597 generic rdata starting with \\#")
			return
		}
	}
	obj := map[string]any{
		"id": uuid.New().String(), "zoneId": zid.String(), "name": body.Name,
		"rrtype": body.Rrtype, "ttl": body.TTL, "rdata": body.Rdata, "revision": "1",
	}
	if body.Rrtype == "OTHER" {
		obj["rrtypeCode"] = body.RrtypeCode
	}
	CreateInDraft(w, r, "dns_records", func() (map[string]any, error) { return obj, nil })
}
