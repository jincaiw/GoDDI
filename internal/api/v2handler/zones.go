// Package v2handler serves the /api/v2 operations.
//
// A v2 response is not a v1 response with a different path. v1 wraps every
// answer in {code, message, data, meta}; the v2 contract forbids extra
// properties and requires {items, nextCursor} or a bare resource. Reusing the
// v1 handler would produce a body the v2 schema rejects, so these handlers map
// real stored data into the v2 shape explicitly.
package v2handler

import (
	"net/http"
	"strconv"
	"strings"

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
