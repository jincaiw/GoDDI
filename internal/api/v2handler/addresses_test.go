package v2handler_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/v2handler"
)

func TestListIPAMAddressesMapsStatusToPlan(t *testing.T) {
	db := newIPAMDB(t)
	// The address handler reads the IPAM service container.
	setIPAMServicesDB(t, db)

	spaceID := seedSpace(t, db)
	subnetID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO ipam_subnets (id, space_id, name, cidr, kind, topology_revision)
		VALUES (?, ?, 's', '198.51.100.0/24', 'SUBNET', 1)`, subnetID, spaceID); err != nil {
		t.Fatal(err)
	}
	for i, tc := range []struct{ status, want string }{
		{"static", "static"}, {"reserved", "reserved"}, {"dhcp", "pool"},
		{"excluded", "excluded"}, {"available", "unassigned"},
	} {
		id := uuid.New().String()
		if _, err := db.Exec(`INSERT INTO ipam_addresses (id, subnet_id, ip_address, status)
			VALUES (?, ?, ?, ?)`, id, subnetID,
			fmt.Sprintf("198.51.100.%d", 10+i), tc.status); err != nil {
			t.Fatal(err)
		}
	}

	rec := httptest.NewRecorder()
	v2handler.ListIPAMAddresses(rec, httptest.NewRequest(http.MethodGet, "/api/v2/ipam/addresses", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Items []v2handler.IPAMAddress `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}

	dumpResponse(t, "getIpamAddresses", rec.Body.Bytes())
	if len(body.Items) != 5 {
		t.Fatalf("items = %d, want 5", len(body.Items))
	}
	plans := map[string]bool{}
	for _, it := range body.Items {
		plans[it.Plan] = true
		if it.SubnetID != subnetID || it.Revision != "0" {
			t.Fatalf("address = %+v", it)
		}
	}
	for _, want := range []string{"static", "reserved", "pool", "excluded", "unassigned"} {
		if !plans[want] {
			t.Fatalf("plan %q not produced; got %v", want, plans)
		}
	}
}

func TestIPAMAddressDetailRefusals(t *testing.T) {
	db := newIPAMDB(t)
	setIPAMServicesDB(t, db)
	_ = db

	rec := httptest.NewRecorder()
	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/ipam/addresses/{id}": v2handler.GetIPAMAddress,
	})
	h.ServeHTTP(rec, chiReq("/api/v2/ipam/addresses/not-a-uuid"))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("non-UUID id status = %d", rec.Code)
	}
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, chiReq("/api/v2/ipam/addresses/"+uuid.New().String()))
	if rec2.Code != http.StatusNotFound {
		t.Fatalf("missing id status = %d", rec2.Code)
	}
}
