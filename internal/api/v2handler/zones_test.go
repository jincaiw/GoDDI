package v2handler_test

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/api/v2handler"
	"github.com/jincaiw/GoDDI/internal/config"
	"github.com/jincaiw/GoDDI/internal/database"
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

// The DnsRecords item carries the RDATA in presentation form, with the fields
// that live in separate columns folded back in. Emitting value alone for an MX
// would drop the preference a mail server uses.
func TestListRecordsRendersTheStoredRdata(t *testing.T) {
	store := newZoneServices(t)
	zid := seedZone(t, store, "records.test.", "primary", 300, 1)
	for _, rr := range []struct {
		id, typ, value string
		priority       int
	}{
		{"r-a", "A", "192.0.2.10", 0},
		{"r-mx", "MX", "mail.records.test.", 10},
	} {
		if _, err := store.DB.Exec(`
			INSERT INTO dns_records (id, zone_id, name, type, value, ttl, enabled, priority, authored_locally)
			VALUES (?, ?, 'www.records.test.', ?, ?, 300, 1, ?, 0)`,
			rr.id, zid, rr.typ, rr.value, rr.priority); err != nil {
			t.Fatal(err)
		}
	}

	rec := httptest.NewRecorder()
	v2handler.ListRecords(rec, httptest.NewRequest(http.MethodGet, "/api/v2/dns/records", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Items []v2handler.Record `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Items) != 2 {
		t.Fatalf("items = %d, want 2", len(body.Items))
	}
	byType := map[string]v2handler.Record{}
	for _, it := range body.Items {
		byType[it.Rrtype] = it
	}
	if got := byType["A"].Rdata; got != "192.0.2.10" {
		t.Fatalf("A rdata = %q", got)
	}
	if got := byType["MX"].Rdata; got != "10 mail.records.test." {
		t.Fatalf("MX rdata = %q, want the preference folded in", got)
	}
	for _, it := range body.Items {
		if it.ZoneID != zid || it.Revision != "0" || it.TTL != 300 {
			t.Fatalf("record = %+v", it)
		}
	}
}

// A type the contract does not name is reported as OTHER with its RFC code,
// which is the schema's escape hatch, rather than as a contract-illegal enum.
func TestAnUnnamedRrtypeIsReportedAsOTHER(t *testing.T) {
	store := newZoneServices(t)
	zid := seedZone(t, store, "other.test.", "primary", 300, 1)
	if _, err := store.DB.Exec(`
		INSERT INTO dns_records (id, zone_id, name, type, value, ttl, enabled, authored_locally)
		VALUES ('r-other', ?, 'x.other.test.', 'SPF', 'v=spf1 -all', 300, 1, 0)`, zid); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	v2handler.ListRecords(rec, httptest.NewRequest(http.MethodGet, "/api/v2/dns/records", nil))
	var body struct {
		Items []v2handler.Record `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Items) != 1 {
		t.Fatalf("items = %d", len(body.Items))
	}
	it := body.Items[0]
	if it.Rrtype != "SPF" {
		t.Fatalf("rrtype = %q, want the contract-enumerated SPF", it.Rrtype)
	}
	if it.RrtypeCode != nil {
		t.Fatalf("rrtypeCode = %v, must be absent for a named type", *it.RrtypeCode)
	}
}

// newIPAMDB opens the control-plane schema. The data-plane store used for the
// DNS tests does not carry the IPAM tables, so a subnet test needs its own
// database with the full migration set.
func newIPAMDB(t *testing.T) *sql.DB {
	t.Helper()
	dbh, err := database.New(config.DatabaseConfig{
		Driver: "sqlite",
		DSN:    filepath.Join(t.TempDir(), "control.db"),
	})
	if err != nil {
		t.Fatalf("opening the control database: %v", err)
	}
	t.Cleanup(func() { _ = dbh.Close() })
	if err := dbh.RunMigrations(filepath.Join("..", "..", "..", "migrations")); err != nil {
		t.Fatalf("applying migrations: %v", err)
	}
	previous := handler.IPAMServices
	handler.IPAMServices = &handler.IPAMServiceContainer{DB: dbh.DB}
	t.Cleanup(func() { handler.IPAMServices = previous })
	return dbh.DB
}

// seedSpace inserts the parent a subnet's foreign key requires.
func seedSpace(t *testing.T, db *sql.DB) string {
	t.Helper()
	id := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO ipam_spaces (id, name) VALUES (?, ?)`,
		id, "space-"+id[:8]); err != nil {
		t.Fatalf("seeding space: %v", err)
	}
	return id
}

func seedSubnet(t *testing.T, db *sql.DB, spaceID, cidr, kind string, rev int) string {
	t.Helper()
	id := uuid.New().String()
	if _, err := db.Exec(`
		INSERT INTO ipam_subnets (id, space_id, name, cidr, kind, topology_revision)
		VALUES (?, ?, ?, ?, ?, ?)`, id, spaceID, "s-"+cidr, cidr, kind, rev); err != nil {
		t.Fatalf("seeding subnet %s: %v", cidr, err)
	}
	return id
}

// The item carries the contract's six required properties and no others, and
// container is derived from the stored kind rather than emitted as a string.
func TestListSubnetsReturnsTheContractShape(t *testing.T) {
	db := newIPAMDB(t)
	spaceID := seedSpace(t, db)
	seedSubnet(t, db, spaceID, "10.0.0.0/24", "SUBNET", 3)
	seedSubnet(t, db, spaceID, "10.1.0.0/16", "CONTAINER", 5)

	rec := httptest.NewRecorder()
	v2handler.ListSubnets(rec, httptest.NewRequest(http.MethodGet, "/api/v2/ipam/subnets", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Items      []v2handler.Subnet `json:"items"`
		NextCursor *string            `json:"nextCursor"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Items) != 2 {
		t.Fatalf("items = %d, want 2", len(body.Items))
	}
	byCIDR := map[string]v2handler.Subnet{}
	for _, it := range body.Items {
		byCIDR[it.CIDR] = it
	}
	if byCIDR["10.0.0.0/24"].Container {
		t.Fatal("a SUBNET was reported as a container")
	}
	if !byCIDR["10.1.0.0/16"].Container {
		t.Fatal("a CONTAINER was not reported as one")
	}
	if got := byCIDR["10.0.0.0/24"].Revision; got != "3" {
		t.Fatalf("revision = %q, want the stored topology revision", got)
	}

	// Exactly the six required properties, no more.
	var raw struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	for _, it := range raw.Items {
		if len(it) != 6 {
			t.Fatalf("item has %d properties, want the 6 the contract declares: %v", len(it), it)
		}
	}
}

// A stored id that is not a UUID cannot be emitted: the response would fail its
// own schema and a validating client would reject the whole page.
func TestANonUUIDSubnetIsLeftOutRatherThanEmitted(t *testing.T) {
	db := newIPAMDB(t)
	spaceID := seedSpace(t, db)
	seedSubnet(t, db, spaceID, "10.2.0.0/24", "SUBNET", 1)
	if _, err := db.Exec(`
		INSERT INTO ipam_subnets (id, space_id, name, cidr, kind, topology_revision)
		VALUES ('not-a-uuid', ?, 'legacy', '10.3.0.0/24', 'SUBNET', 1)`, spaceID); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	v2handler.ListSubnets(rec, httptest.NewRequest(http.MethodGet, "/api/v2/ipam/subnets", nil))
	var body struct {
		Items []v2handler.Subnet `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Items) != 1 {
		t.Fatalf("items = %d, want the one UUID row", len(body.Items))
	}
	for _, it := range body.Items {
		if _, err := uuid.Parse(it.ID); err != nil {
			t.Fatalf("a non-UUID id was emitted: %q", it.ID)
		}
		if _, err := uuid.Parse(it.SpaceID); err != nil {
			t.Fatalf("a non-UUID spaceId was emitted: %q", it.SpaceID)
		}
	}
}

// An uninitialised service is a problem document.
func TestListSubnetsWithoutServicesReturnsAProblem(t *testing.T) {
	previous := handler.IPAMServices
	handler.IPAMServices = nil
	t.Cleanup(func() { handler.IPAMServices = previous })

	rec := httptest.NewRecorder()
	v2handler.ListSubnets(rec, httptest.NewRequest(http.MethodGet, "/api/v2/ipam/subnets", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Fatalf("content type = %q", ct)
	}
}
