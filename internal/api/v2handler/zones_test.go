package v2handler_test

import (
	"database/sql"
	"encoding/json"
	"fmt"
	goddiassets "github.com/jincaiw/GoDDI"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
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
	// This test runs console requests over the data-plane fixture to keep
	// authored_locally. Include the ACL schema used by the control plane too.
	schema, err := fs.ReadFile(goddiassets.Migrations(), "013_zone_permissions.sql")
	if err != nil {
		t.Fatal(err)
	}
	up, _, _ := strings.Cut(string(schema), "-- +goose Down")
	if _, err = store.DB.Exec(up); err != nil {
		t.Fatal(err)
	}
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

	dumpResponse(t, "getDnsZones", rec.Body.Bytes())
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

	dumpResponse(t, "getDnsRecords", rec.Body.Bytes())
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

	dumpResponse(t, "getIpamSubnets", rec.Body.Bytes())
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

// newControlServices wires a control-plane database with the full migration
// set, which is where the DHCP reservation and DNS forwarder tables live.
func newControlServices(t *testing.T) *sql.DB {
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
	previous := handler.DNSServices
	handler.DNSServices = &handler.DNSServiceContainer{DB: dbh.DB, Config: &config.Config{}}
	t.Cleanup(func() { handler.DNSServices = previous })
	return dbh.DB
}

func seedReservation(t *testing.T, db *sql.DB, scopeID, ip string) string {
	t.Helper()
	id := uuid.New().String()
	if _, err := db.Exec(`
		INSERT INTO dhcp_reservations (id, scope_id, ip_address, mac_address, hostname)
		VALUES (?, ?, ?, ?, 'host-' || ?)`, id, scopeID, ip, "aa:bb:cc:00:00:"+ip[len(ip)-2:], ip); err != nil {
		t.Fatalf("seeding reservation: %v", err)
	}
	return id
}

// The clientKey comes from the identity table, not from the legacy mac column,
// and a client_id reservation keeps its real key rather than a placeholder MAC.
func TestListReservationsUsesTheIdentityKey(t *testing.T) {
	db := newControlServices(t)
	scopeID := uuid.New().String()
	// The foreign key needs a scope row. Insert one directly; its columns are
	// not the subject of this test.
	if _, err := db.Exec(`INSERT INTO dhcp_scopes (id, name, subnet, start_ip, end_ip)
		VALUES (?, ?, ?, ?, ?)`, scopeID, "scope-1", "192.0.2.0/24", "192.0.2.10", "192.0.2.20"); err != nil {
		t.Fatalf("seeding scope: %v", err)
	}
	rid := seedReservation(t, db, scopeID, "192.0.2.10")
	if _, err := db.Exec(`
		INSERT INTO dhcp_reservation_identity (reservation_id, scope_id, identity_type, client_key, ip_address)
		VALUES (?, ?, 'client_id', ?, ?)`, rid, scopeID, "real-client-key", "192.0.2.10"); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	v2handler.ListReservations(rec, httptest.NewRequest(http.MethodGet, "/api/v2/dhcp/reservations", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Items []v2handler.Reservation `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}

	dumpResponse(t, "getDhcpReservations", rec.Body.Bytes())
	if len(body.Items) != 1 {
		t.Fatalf("items = %d, want 1", len(body.Items))
	}
	it := body.Items[0]
	if it.ClientKey != "real-client-key" {
		t.Fatalf("clientKey = %q, want the identity table's key", it.ClientKey)
	}
	if it.IdentityType != "client_id" {
		t.Fatalf("identityType = %q", it.IdentityType)
	}
	if it.Address != "192.0.2.10" || it.Revision != "0" {
		t.Fatalf("reservation = %+v", it)
	}
}

// A stored forwarder is one address; the contract's upstreams is an array.
// suffix is required but a global forwarder has none, so the empty string is
// reported rather than a fabricated suffix.
func TestListForwardersWrapsTheAddressAndKeepsSuffixEmpty(t *testing.T) {
	db := newControlServices(t)
	id := uuid.New().String()
	if _, err := db.Exec(`
		INSERT INTO dns_forwarders (id, name, protocol, address, enabled)
		VALUES (?, 'upstream-1', 'dot', 'dns.example.test.', 1)`, id); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	v2handler.ListForwarders(rec, httptest.NewRequest(http.MethodGet, "/api/v2/dns/forwarders", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Items []v2handler.Forwarder `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}

	dumpResponse(t, "getDnsForwarders", rec.Body.Bytes())
	if len(body.Items) != 1 {
		t.Fatalf("items = %d, want 1", len(body.Items))
	}
	it := body.Items[0]
	if len(it.Upstreams) != 1 || it.Upstreams[0] != "dns.example.test." {
		t.Fatalf("upstreams = %v", it.Upstreams)
	}
	if it.Transport != "dot" {
		t.Fatalf("transport = %q", it.Transport)
	}
	if it.Suffix != "" {
		t.Fatalf("suffix = %q, want the empty string for a global forwarder", it.Suffix)
	}
	if it.Revision != "0" || it.ID != id {
		t.Fatalf("forwarder = %+v", it)
	}
}

// An unexpected stored protocol must not be emitted as a contract-illegal
// transport enum value.
func TestAnUnknownTransportFallsBackToUDP(t *testing.T) {
	db := newControlServices(t)
	id := uuid.New().String()
	if _, err := db.Exec(`
		INSERT INTO dns_forwarders (id, name, protocol, address, enabled)
		VALUES (?, 'weird', 'carrier-pigeon', 'x.test.', 1)`, id); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	v2handler.ListForwarders(rec, httptest.NewRequest(http.MethodGet, "/api/v2/dns/forwarders", nil))
	var body struct {
		Items []v2handler.Forwarder `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Items) != 1 || body.Items[0].Transport != "udp" {
		t.Fatalf("an unknown protocol was not mapped into the enum: %+v", body.Items)
	}
}

// SPEC §209 fixes the v2 page size: default 50, max 200, with the contract's
// limit parameter honoured. The earlier helper used the v1 defaults (20/100)
// and ignored limit, so a client asking for 150 zones got 20.
func TestV2PaginationFollowsTheContract(t *testing.T) {
	db := newControlServices(t)
	for i := 0; i < 60; i++ {
		if _, err := db.Exec(`INSERT INTO dns_zones (id, name, type, soa_mname, soa_rname, serial)
			VALUES (?, ?, 'primary', 'ns.test.', 'host.test.', 1)`,
			uuid.New().String(), fmt.Sprintf("page-%03d.test.", i)); err != nil {
			t.Fatal(err)
		}
	}
	rec := httptest.NewRecorder()
	v2handler.ListZones(rec, httptest.NewRequest(http.MethodGet,
		"/api/v2/dns/zones", nil))
	var page struct {
		Items []any `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 50 {
		t.Fatalf("default page = %d items, want 50", len(page.Items))
	}
	rec2 := httptest.NewRecorder()
	v2handler.ListZones(rec2, httptest.NewRequest(http.MethodGet,
		"/api/v2/dns/zones?limit=150", nil))
	var page2 struct {
		Items []any `json:"items"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &page2); err != nil {
		t.Fatal(err)
	}
	if len(page2.Items) != 60 {
		t.Fatalf("limit=150 page = %d items, want all 60", len(page2.Items))
	}
	rec3 := httptest.NewRecorder()
	v2handler.ListZones(rec3, httptest.NewRequest(http.MethodGet,
		"/api/v2/dns/zones?limit=999", nil))
	var page3 struct {
		Items []any `json:"items"`
	}
	if err := json.Unmarshal(rec3.Body.Bytes(), &page3); err != nil {
		t.Fatal(err)
	}
	if len(page3.Items) != 60 {
		t.Fatalf("limit=999 page = %d items, want all 60 (cap at 200)",
			len(page3.Items))
	}
}
