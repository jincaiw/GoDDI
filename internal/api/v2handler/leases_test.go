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

// conflict is not a stable visible state -- it needs an operator decision --
// and has no contract enum value, so such a row is left out rather than
// mislabelled as another state.
func TestListDHCPLeasesMapsStateAndVersion(t *testing.T) {
	db := newControlServices(t)
	v2handler.SetEpochReader(func() int64 { return 7 })
	t.Cleanup(func() { v2handler.SetEpochReader(nil) })
	scopeID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO dhcp_scopes (id, name, subnet, start_ip, end_ip)
		VALUES (?, 'scope-1', '192.0.2.0/24', '192.0.2.10', '192.0.2.20')`, scopeID); err != nil {
		t.Fatal(err)
	}
	for i, tc := range []struct {
		status string
		want   bool
	}{
		{"active", true}, {"offered", true}, {"conflict", false},
	} {
		if _, err := db.Exec(`INSERT INTO dhcp_leases
			(id, scope_id, ip_address, mac_address, lease_start, lease_end, status, last_seen, generation)
			VALUES (?, ?, ?, 'aa:bb:cc:00:00:01', '2026-01-01T00:00:00Z', '2027-01-01T00:00:00Z', ?, '2026-01-01T00:00:00Z', ?)`,
			uuid.New().String(), scopeID, fmt.Sprintf("192.0.2.%d", 10+i), tc.status, i+1); err != nil {
			t.Fatal(err)
		}
	}

	rec := httptest.NewRecorder()
	v2handler.ListDHCPLeases(rec, httptest.NewRequest(http.MethodGet, "/api/v2/dhcp/leases", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Items []v2handler.DHCPLease `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}

	dumpResponse(t, "getDhcpLeases", rec.Body.Bytes())
	if len(body.Items) != 2 {
		t.Fatalf("items = %d, want only active and offered", len(body.Items))
	}
	states := map[string]bool{}
	for _, it := range body.Items {
		states[it.State] = true
		if it.Epoch != "7" || it.ScopeID != scopeID || it.Version == "" {
			t.Fatalf("lease = %+v", it)
		}
	}
	if !states["active"] || !states["offered"] {
		t.Fatalf("states = %v", states)
	}
}
