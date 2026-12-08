package v2handler_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/v2handler"
	"github.com/jincaiw/GoDDI/internal/dns/dnsview"
)

// The view store must actually restrict zone visibility, not merely exist.
// A zone bound to a view is hidden from a client another view claims.
func TestAViewRestrictsZoneVisibility(t *testing.T) {
	db := newIPAMDB(t)
	store := dnsview.NewStore()
	internalID, externalID := uuid.New().String(), uuid.New().String()
	if _, err := db.Exec(`
		INSERT INTO dns_views (id, name, source_cidrs, priority) VALUES
		(?, 'internal', '["192.0.2.0/24"]', 10),
		(?, 'external', '["198.51.100.0/24"]', 5)`, internalID, externalID); err != nil {
		t.Fatal(err)
	}
	if err := store.Load(db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		INSERT INTO dns_zones (id, name, type, view_id, soa_mname, soa_rname, serial)
		VALUES (?, 'secret.example.', 'primary', ?, 'ns.example.', 'host.example.', 1)`,
		uuid.New().String(), internalID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		INSERT INTO dns_zones (id, name, type, soa_mname, soa_rname, serial)
		VALUES (?, 'public.example.', 'primary', 'ns.example.', 'host.example.', 1)`,
		uuid.New().String()); err != nil {
		t.Fatal(err)
	}

	// A client claimed by the external view cannot see the internal zone.
	if store.Allows(db, "198.51.100.10", "secret.example.") {
		t.Fatal("the external view could see the internal zone")
	}
	// A client claimed by the internal view can.
	if !store.Allows(db, "192.0.2.10", "secret.example.") {
		t.Fatal("the internal view could not see its own zone")
	}
	// A global zone is visible to both.
	if !store.Allows(db, "198.51.100.10", "public.example.") {
		t.Fatal("the external view could not see a global zone")
	}
}

// With no views configured, every zone stays visible -- a server that never
// set up split-horizon DNS behaves exactly as before.
func TestNoViewsMeansNoRestriction(t *testing.T) {
	db := newIPAMDB(t)
	store := dnsview.NewStore()
	if err := store.Load(db); err != nil {
		t.Fatal(err)
	}
	if !store.Allows(db, "203.0.113.10", "any.example.") {
		t.Fatal("an unconfigured view store hid a zone")
	}
}

func TestListDNSViewsReturnsTheContractShape(t *testing.T) {
	db := newControlServices(t)
	id := uuid.New().String()
	if _, err := db.Exec(`
		INSERT INTO dns_views (id, name, source_cidrs, priority, revision)
		VALUES (?, 'internal', '["192.0.2.0/24"]', 10, 2)`, id); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	v2handler.ListDNSViews(rec, httptest.NewRequest(http.MethodGet, "/api/v2/dns/views", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Items []v2handler.DNSView `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}

	dumpResponse(t, "getDnsViews", rec.Body.Bytes())
	if len(body.Items) != 1 || body.Items[0].ID != id ||
		body.Items[0].Revision != "2" || len(body.Items[0].SourceCIDRs) != 1 {
		t.Fatalf("views = %+v", body.Items)
	}
}
