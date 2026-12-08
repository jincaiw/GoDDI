package v2handler_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/v2handler"
)

// The contract's conditional requires delegatedPrefixLength exactly for a
// prefix_delegation pool and forbids it otherwise. The stored kind already
// uses the contract's enum, so it is copied and the conditional honoured.
func TestListDHCPPoolsHonoursTheDelegationConditional(t *testing.T) {
	db := newIPAMDB(t)
	setDNSServicesDB(t, db)

	scopeID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO dhcp_scopes (id, name, subnet, start_ip, end_ip)
		VALUES (?, 'v6-scope', '2001:db8::/64', '2001:db8::10', '2001:db8::ff')`, scopeID); err != nil {
		t.Fatal(err)
	}
	addrID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO dhcp_v6_pools (id, scope_id, kind, start_ip, end_ip, enabled, revision)
		VALUES (?, ?, 'address', '2001:db8::10', '2001:db8::50', 1, 2)`, addrID, scopeID); err != nil {
		t.Fatal(err)
	}
	pdID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO dhcp_v6_pools (id, scope_id, kind, start_ip, end_ip, delegated_prefix_length, enabled, revision)
		VALUES (?, ?, 'prefix_delegation', '2001:db8:1::', '2001:db8:ffff::', 56, 1, 3)`, pdID, scopeID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO dhcp_v6_pool_exclusions (id, pool_id, start_ip, end_ip)
		VALUES (?, ?, '2001:db8::20', '2001:db8::25')`, uuid.New().String(), addrID); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	v2handler.ListDHCPPools(rec, httptest.NewRequest(http.MethodGet, "/api/v2/dhcp/pools", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Items []v2handler.DHCPPool `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}

	dumpResponse(t, "getDhcpPools", rec.Body.Bytes())
	if len(body.Items) != 2 {
		t.Fatalf("items = %d, want 2", len(body.Items))
	}
	byID := map[string]v2handler.DHCPPool{}
	for _, it := range body.Items {
		byID[it.ID] = it
	}
	addr := byID[addrID]
	if addr.Kind != "address" || addr.DelegatedPrefixLength != nil {
		t.Fatalf("address pool carried a delegated length: %+v", addr)
	}
	if len(addr.Exclusions) != 1 || addr.Exclusions[0].Start != "2001:db8::20" {
		t.Fatalf("exclusions = %+v", addr.Exclusions)
	}
	pd := byID[pdID]
	if pd.Kind != "prefix_delegation" || pd.DelegatedPrefixLength == nil || *pd.DelegatedPrefixLength != 56 {
		t.Fatalf("prefix delegation pool = %+v", pd)
	}
	if pd.Revision != "3" || pd.ScopeID != scopeID {
		t.Fatalf("pool = %+v", pd)
	}
}

// A non-UUID id is refused, and a missing one is a problem document.
func TestAPoolDetailRefusals(t *testing.T) {
	db := newIPAMDB(t)
	setDNSServicesDB(t, db)
	_ = db

	rec := httptest.NewRecorder()
	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/dhcp/pools/{id}": v2handler.GetDHCPPool,
	})
	h.ServeHTTP(rec, chiReq("/api/v2/dhcp/pools/not-a-uuid"))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("non-UUID id status = %d", rec.Code)
	}
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, chiReq("/api/v2/dhcp/pools/"+uuid.New().String()))
	if rec2.Code != http.StatusNotFound {
		t.Fatalf("missing id status = %d", rec2.Code)
	}
}
