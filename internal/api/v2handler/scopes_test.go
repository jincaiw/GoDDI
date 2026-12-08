package v2handler_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/v2handler"
)

// subnetId is a required UUID, so a scope is reported only when an active IPAM
// subnet with the same CIDR exists. Inventing one would point the client at a
// subnet that does not exist.
func TestListDHCPScopesResolvesTheSubnetId(t *testing.T) {
	db := newIPAMDB(t)
	// The v2 scope handler reads the DNS service container's DB; point it at
	// the same control database.
	setDNSServicesDB(t, db)

	spaceID := seedSpace(t, db)
	subnetID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO ipam_subnets (id, space_id, name, cidr, kind, topology_revision, lifecycle_state)
		VALUES (?, ?, 's', '192.0.2.0/24', 'SUBNET', 1, 'active')`, subnetID, spaceID); err != nil {
		t.Fatal(err)
	}
	scopeID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO dhcp_scopes (id, name, subnet, start_ip, end_ip, lease_time, enabled, interface)
		VALUES (?, 'scope-a', '192.0.2.0/24', '192.0.2.10', '192.0.2.20', 3600, 1, 'eth0')`, scopeID); err != nil {
		t.Fatal(err)
	}
	// A scope with no matching subnet must be left out rather than reported
	// with an empty or invented subnetId.
	if _, err := db.Exec(`INSERT INTO dhcp_scopes (id, name, subnet, start_ip, end_ip)
		VALUES (?, 'orphan', '203.0.113.0/24', '203.0.113.10', '203.0.113.20')`, uuid.New().String()); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	v2handler.ListDHCPScopes(rec, httptest.NewRequest(http.MethodGet, "/api/v2/dhcp/scopes", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Items []v2handler.DHCPScope `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}

	dumpResponse(t, "getDhcpScopes", rec.Body.Bytes())
	if len(body.Items) != 1 {
		t.Fatalf("items = %d, want only the scope with an active subnet", len(body.Items))
	}
	it := body.Items[0]
	if it.SubnetID != subnetID || it.LeaseSeconds != 3600 || !it.Enabled || it.Name != "scope-a" {
		t.Fatalf("scope = %+v", it)
	}
	if len(it.DirectInterfaces) != 1 || it.DirectInterfaces[0] != "eth0" {
		t.Fatalf("directInterfaces = %v", it.DirectInterfaces)
	}
}
