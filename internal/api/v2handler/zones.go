// Package v2handler serves the /api/v2 operations.
//
// A v2 response is not a v1 response with a different path. v1 wraps every
// answer in {code, message, data, meta}; the v2 contract forbids extra
// properties and requires {items, nextCursor} or a bare resource. Reusing the
// v1 handler would produce a body the v2 schema rejects, so these handlers map
// real stored data into the v2 shape explicitly.
package v2handler

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/api/response"
	"github.com/jincaiw/GoDDI/internal/dns/zone"
)

// Zone is the v2 DnsZones object. Only fields the contract declares are
// present: additionalProperties is false, so an extra field is a contract
// violation rather than a harmless addition.
type Zone struct {
	Name       string `json:"name"`
	Kind       string `json:"kind"`
	DefaultTTL int    `json:"defaultTtl"`
	ID         string `json:"id"`
	Revision   string `json:"revision"`
}

// ZoneList is the GET /api/v2/dns/zones response.
type ZoneList struct {
	Items      []Zone  `json:"items"`
	NextCursor *string `json:"nextCursor"`
}

// v2Kind maps a stored zone type onto the contract's kind enum.
//
// reverse, allowed, blocked and catalog zones exist in the product but are not
// values of the v2 kind enum. Emitting one would make the response fail its own
// schema. They are reported as "primary" because that is what they behave as
// for the fields this object exposes: they hold locally authored records.
// Their distinguishing behaviour is available through their own endpoints.
func v2Kind(t string) string {
	switch zone.ZoneType(strings.ToLower(strings.TrimSpace(t))) {
	case zone.ZoneTypeSecondary:
		return "secondary"
	case zone.ZoneTypeForward:
		return "forward"
	case zone.ZoneTypeStub:
		return "stub"
	default:
		return "primary"
	}
}

// ListZones handles GET /api/v2/dns/zones.
//
// It reads the same store as v1, so the items are the real zones on this node,
// not fixtures. Pagination uses the contract's nextCursor rather than v1's meta
// block; a null cursor means there is no further page.
func ListZones(w http.ResponseWriter, r *http.Request) {
	if handler.DNSServices == nil || handler.DNSServices.DB == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "DNS services are not initialized")
		return
	}
	page, pageSize := response.ParsePagination(r)
	filter := zone.ZoneFilter{Page: page, PageSize: pageSize}
	if t := r.URL.Query().Get("type"); t != "" {
		filter.Type = t
	}
	if n := r.URL.Query().Get("name"); n != "" {
		filter.Name = n
	}
	// The manager is built from the container this request sees rather than
	// from the package-level singleton. The singleton is bound to whichever
	// store was first initialised in the process, which is fine for a running
	// server and wrong for anything that opens a second store -- including a
	// test. Reading through the container keeps the handler honest about which
	// database it is answering from.
	mgr := zone.NewZoneManager(handler.DNSServices.DB, handler.DNSServices.ZoneStore)
	zones, total, err := mgr.ListZones(filter)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "listing zones failed")
		return
	}
	items := make([]Zone, 0, len(zones))
	for _, zd := range zones {
		ttl := zd.DefaultTTL
		if ttl < 0 || ttl > 2147483647 {
			// The contract bounds defaultTtl; an out-of-range stored value is
			// clamped rather than emitted as a schema violation.
			ttl = 0
		}
		items = append(items, Zone{
			Name: zd.Name, Kind: v2Kind(zd.Type), DefaultTTL: ttl,
			ID: zd.ID, Revision: strconv.FormatUint(uint64(zd.Serial), 10),
		})
	}
	var next *string
	if int64(page*pageSize) < total {
		c := strconv.Itoa(page + 1)
		next = &c
	}
	writeV2JSON(w, http.StatusOK, ZoneList{Items: items, NextCursor: next})
}

// CreateDNSZone handles POST /api/v2/dns/zones.
//
// The zone is appended to a draft's change set; the live zone table is
// untouched until validate and publish. Every contract enum and UUID reference
// is checked at write time so a draft cannot carry a zone the publish path
// would have to reject for a reason the operator could have seen immediately.
func CreateDNSZone(w http.ResponseWriter, r *http.Request) {
	r = captureDraftDigest(r)
	var body struct {
		Name        string `json:"name"`
		ViewID      string `json:"viewId"`
		Kind        string `json:"kind"`
		DefaultTTL  int    `json:"defaultTtl"`
		Description string `json:"description"`
		Primaries   []struct {
			Host      string `json:"host"`
			Port      int    `json:"port"`
			TSIGKeyID string `json:"tsigKeyId"`
		} `json:"primaries"`
		NotifyTargets []struct {
			Host      string `json:"host"`
			Port      int    `json:"port"`
			TSIGKeyID string `json:"tsigKeyId"`
		} `json:"notifyTargets"`
		TransferACL []string `json:"transferAcl"`
		ForwarderID string   `json:"forwarderId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a JSON body is required")
		return
	}
	if strings.TrimSpace(body.Name) == "" || len(body.Name) > 4096 {
		writeV2Error(w, http.StatusBadRequest, "name must be 1-4096 characters")
		return
	}
	switch body.Kind {
	case "primary", "secondary", "forward", "stub":
	default:
		writeV2Error(w, http.StatusBadRequest, "kind is not a contract enum value")
		return
	}
	if body.DefaultTTL < 0 || body.DefaultTTL > 2147483647 {
		writeV2Error(w, http.StatusBadRequest, "defaultTtl is out of range")
		return
	}
	obj := map[string]any{
		"id": uuid.New().String(), "name": body.Name, "kind": body.Kind,
		"defaultTtl": body.DefaultTTL, "revision": "1",
	}
	if body.ViewID != "" {
		v, err := uuid.Parse(body.ViewID)
		if err != nil {
			writeV2Error(w, http.StatusBadRequest, "viewId must be a UUID")
			return
		}
		obj["viewId"] = v.String()
	}
	if body.Description != "" {
		if len(body.Description) > 4096 {
			writeV2Error(w, http.StatusBadRequest, "description is too long")
			return
		}
		obj["description"] = body.Description
	}
	if len(body.Primaries) > 16 || len(body.NotifyTargets) > 64 || len(body.TransferACL) > 128 {
		writeV2Error(w, http.StatusBadRequest, "a list exceeds the contract max items")
		return
	}
	type endpoint struct {
		host, tsig string
		port       int
	}
	checkEndpoints := func(items []endpoint) bool {
		for _, e := range items {
			if len(e.host) < 1 || len(e.host) > 253 || e.port < 1 || e.port > 65535 {
				return false
			}
			if e.tsig != "" {
				if _, err := uuid.Parse(e.tsig); err != nil {
					return false
				}
			}
		}
		return true
	}
	if len(body.Primaries) > 0 {
		items := make([]endpoint, 0, len(body.Primaries))
		for _, p := range body.Primaries {
			items = append(items, endpoint{p.Host, p.TSIGKeyID, p.Port})
		}
		if !checkEndpoints(items) {
			writeV2Error(w, http.StatusBadRequest, "a primary endpoint is invalid")
			return
		}
		obj["primaries"] = body.Primaries
	}
	if len(body.NotifyTargets) > 0 {
		items := make([]endpoint, 0, len(body.NotifyTargets))
		for _, n := range body.NotifyTargets {
			items = append(items, endpoint{n.Host, n.TSIGKeyID, n.Port})
		}
		if !checkEndpoints(items) {
			writeV2Error(w, http.StatusBadRequest, "a notify target is invalid")
			return
		}
		obj["notifyTargets"] = body.NotifyTargets
	}
	if len(body.TransferACL) > 0 {
		for _, c := range body.TransferACL {
			if len(c) > 128 {
				writeV2Error(w, http.StatusBadRequest, "a transfer ACL entry is too long")
				return
			}
		}
		obj["transferAcl"] = body.TransferACL
	}
	if body.ForwarderID != "" {
		f, err := uuid.Parse(body.ForwarderID)
		if err != nil {
			writeV2Error(w, http.StatusBadRequest, "forwarderId must be a UUID")
			return
		}
		obj["forwarderId"] = f.String()
	}
	CreateInDraft(w, r, "dns_zone", func() (map[string]any, error) { return obj, nil })
}
