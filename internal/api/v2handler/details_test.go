package v2handler_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/v2handler"
)

func chiReq(path string) *http.Request {
	return httptest.NewRequest(http.MethodGet, path, nil)
}

// A detail response is the bare object, not a one-item list. The contract's
// detail schema has no items/nextCursor, so wrapping would fail it.
func TestGetZoneReturnsTheBareObject(t *testing.T) {
	db := newZoneServices(t)
	id := seedZone(t, db, "detail.test.", "primary", 600, 9)

	rec := httptest.NewRecorder()
	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/dns/zones/{id}": v2handler.GetZone,
	})
	h.ServeHTTP(rec, chiReq("/api/v2/dns/zones/"+id))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var raw map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if len(raw) != 5 {
		t.Fatalf("detail has %d properties, want the bare 5: %v", len(raw), raw)
	}
	if _, ok := raw["items"]; ok {
		t.Fatal("a detail response carried an items envelope")
	}
	if raw["revision"] != "9" || raw["defaultTtl"] != float64(600) {
		t.Fatalf("detail = %v", raw)
	}
}

// A non-UUID id is a bad request, and a missing one is a 404 problem, not an
// empty object that a client could mistake for a real zone.
func TestDetailRefusals(t *testing.T) {
	db := newZoneServices(t)
	_ = db
	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/dns/zones/{id}": v2handler.GetZone,
	})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, chiReq("/api/v2/dns/zones/not-a-uuid"))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("non-UUID id status = %d", rec.Code)
	}

	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, chiReq("/api/v2/dns/zones/"+uuid.New().String()))
	if rec2.Code != http.StatusNotFound {
		t.Fatalf("missing id status = %d", rec2.Code)
	}
	if ct := rec2.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Fatalf("a 404 is not a problem document: %q", ct)
	}
}

// The subnet detail derives container from kind and reports the topology
// revision, exactly as the list does.
func TestGetSubnetDetail(t *testing.T) {
	db := newIPAMDB(t)
	spaceID := seedSpace(t, db)
	id := seedSubnet(t, db, spaceID, "10.4.0.0/16", "CONTAINER", 4)

	rec := httptest.NewRecorder()
	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/ipam/subnets/{id}": v2handler.GetSubnet,
	})
	h.ServeHTTP(rec, chiReq("/api/v2/ipam/subnets/"+id))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var body v2handler.Subnet
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if !body.Container || body.Revision != "4" || body.CIDR != "10.4.0.0/16" {
		t.Fatalf("detail = %+v", body)
	}
}
