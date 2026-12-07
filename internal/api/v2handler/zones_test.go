package v2handler_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/api/v2handler"
	"github.com/jincaiw/GoDDI/internal/config"
	"github.com/jincaiw/GoDDI/internal/dataplane"
	"github.com/jincaiw/GoDDI/internal/dns/zone"
)

// newZoneServices wires the real zone store the v2 handler reads, so the test
// asserts against stored data rather than a stub.
func newZoneServices(t *testing.T) *dataplane.Store {
	t.Helper()
	store, err := dataplane.Open(config.DataPlaneZone, filepath.Join(t.TempDir(), "zones.db"))
	if err != nil {
		t.Fatalf("opening the zone store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	zs := zone.NewStore(store.DB)
	t.Cleanup(func() { zs.Close() })
	previous := handler.DNSServices
	handler.DNSServices = &handler.DNSServiceContainer{DB: store.DB, ZoneStore: zs, Config: &config.Config{}}
	t.Cleanup(func() { handler.DNSServices = previous })
	return store
}

func seedZone(t *testing.T, store *dataplane.Store, name, kind string, ttl, serial int) string {
	t.Helper()
	id := uuid.New().String()
	if _, err := store.DB.Exec(`
		INSERT INTO dns_zones (id, name, type, soa_mname, soa_rname, serial, default_ttl, enabled)
		VALUES (?, ?, ?, 'ns1.example.test.', 'admin.example.test.', ?, ?, 1)`,
		id, name, kind, serial, ttl); err != nil {
		t.Fatalf("seeding zone %s: %v", name, err)
	}
	return id
}

// The v2 body must be the contract's shape: {items, nextCursor} with no extra
// properties. v1's {code, message, data, meta} would fail the v2 schema.
func TestListZonesReturnsTheContractShape(t *testing.T) {
	store := newZoneServices(t)
	seedZone(t, store, "example.test.", "primary", 300, 7)

	rec := httptest.NewRecorder()
	v2handler.ListZones(rec, httptest.NewRequest(http.MethodGet, "/api/v2/dns/zones", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("content type = %q", ct)
	}

	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body is not JSON: %v", err)
	}
	// additionalProperties is false, so the envelope must hold exactly these.
	if len(body) != 2 {
		t.Fatalf("envelope has %d properties, want items and nextCursor only: %v", len(body), body)
	}
	if _, ok := body["items"]; !ok {
		t.Fatal("no items")
	}
	if _, ok := body["nextCursor"]; !ok {
		t.Fatal("no nextCursor")
	}
	if _, ok := body["code"]; ok {
		t.Fatal("the v1 envelope leaked into the v2 response")
	}

	items, _ := body["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("items = %d, want 1", len(items))
	}
	item, _ := items[0].(map[string]any)
	// The contract declares exactly these five properties as required.
	for _, k := range []string{"name", "kind", "defaultTtl", "id", "revision"} {
		if _, ok := item[k]; !ok {
			t.Fatalf("item is missing %q: %v", k, item)
		}
	}
	if len(item) != 5 {
		t.Fatalf("item has %d properties, want the 5 the contract declares: %v", len(item), item)
	}
	if item["name"] != "example.test." {
		t.Fatalf("name = %v", item["name"])
	}
	if item["kind"] != "primary" {
		t.Fatalf("kind = %v", item["kind"])
	}
	if item["revision"] != "7" {
		t.Fatalf("revision = %v, want the stored serial as a decimal string", item["revision"])
	}
	if _, err := uuid.Parse(item["id"].(string)); err != nil {
		t.Fatalf("id is not a UUID: %v", item["id"])
	}
}

// kind is an enum in the contract. A stored type outside it must not be emitted
// verbatim, or the response fails its own schema.
func TestEveryStoredZoneTypeMapsToAContractKind(t *testing.T) {
	store := newZoneServices(t)
	allowed := map[string]bool{"primary": true, "secondary": true, "forward": true, "stub": true}
	for i, kind := range []string{"primary", "secondary", "forward", "stub", "reverse", "allowed", "blocked", "catalog"} {
		seedZone(t, store, kind+".test.", kind, 300, i+1)
	}

	rec := httptest.NewRecorder()
	v2handler.ListZones(rec, httptest.NewRequest(http.MethodGet, "/api/v2/dns/zones", nil))
	var body struct {
		Items []struct {
			Name string `json:"name"`
			Kind string `json:"kind"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Items) != 8 {
		t.Fatalf("items = %d, want all 8 stored zones", len(body.Items))
	}
	for _, it := range body.Items {
		if !allowed[it.Kind] {
			t.Fatalf("%s produced kind %q, which is not in the contract enum", it.Name, it.Kind)
		}
	}
}

// An uninitialised service is a 503 problem document, not a v1 error envelope.
func TestAnUninitialisedServiceReturnsAProblem(t *testing.T) {
	previous := handler.DNSServices
	handler.DNSServices = nil
	t.Cleanup(func() { handler.DNSServices = previous })

	rec := httptest.NewRecorder()
	v2handler.ListZones(rec, httptest.NewRequest(http.MethodGet, "/api/v2/dns/zones", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Fatalf("content type = %q", ct)
	}
	var p map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("problem is not JSON: %v", err)
	}
	if p["status"] != float64(http.StatusServiceUnavailable) {
		t.Fatalf("problem status = %v", p["status"])
	}
}

// A nextCursor is present exactly when another page exists.
func TestNextCursorIsPresentOnlyWhenAnotherPageExists(t *testing.T) {
	store := newZoneServices(t)
	for i := 0; i < 3; i++ {
		seedZone(t, store, "z"+string(rune('a'+i))+".test.", "primary", 300, i+1)
	}
	rec := httptest.NewRecorder()
	v2handler.ListZones(rec, httptest.NewRequest(http.MethodGet, "/api/v2/dns/zones?page=1&page_size=2", nil))
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	items, _ := body["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("items = %d, want the requested page size", len(items))
	}
	if body["nextCursor"] == nil {
		t.Fatal("no cursor although a second page exists")
	}

	rec2 := httptest.NewRecorder()
	v2handler.ListZones(rec2, httptest.NewRequest(http.MethodGet, "/api/v2/dns/zones?page=1&page_size=10", nil))
	var body2 map[string]any
	if err := json.Unmarshal(rec2.Body.Bytes(), &body2); err != nil {
		t.Fatal(err)
	}
	if body2["nextCursor"] != nil {
		t.Fatalf("a cursor was emitted on the last page: %v", body2["nextCursor"])
	}
}
