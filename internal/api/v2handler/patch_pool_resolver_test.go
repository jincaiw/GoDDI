package v2handler_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/v2handler"
	"github.com/jincaiw/GoDDI/internal/configdraft"
)

// Resolver settings are global: the draft must be bound to "global", and an
// edit applies through the same merge-patch CAS as any other resource.
func TestPatchDNSResolverUsesGlobalDraft(t *testing.T) {
	db := newControlServices(t)
	ds := configdraft.New(db)
	v2handler.SetDraftService(ds)
	t.Cleanup(func() { v2handler.SetDraftService(nil) })
	d, err := ds.Create("dns_resolver", "global", 0,
		json.RawMessage(`{"enabled":true,"cacheEntries":100}`), "alice")
	if err != nil {
		t.Fatal(err)
	}
	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/dns/resolver": v2handler.PatchDNSResolver,
	})
	r := httptest.NewRequest(http.MethodPatch, "/api/v2/dns/resolver",
		bytes.NewBufferString(`{"cacheEntries":200}`))
	r.Header.Set("X-Draft-Id", d.ID)
	r.Header.Set("X-Draft-If-Match", d.ETag())
	r.Header.Set("Idempotency-Key", "idem-key-patch-resolver-001")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	updated, _ := ds.Get(d.ID)
	var content map[string]any
	_ = json.Unmarshal(updated.Content, &content)
	if content["cacheEntries"] != float64(200) || content["enabled"] != true {
		t.Fatalf("content = %v", content)
	}
}

func TestPatchDHCPPoolUsesDraftCAS(t *testing.T) {
	db := newControlServices(t)
	ds := configdraft.New(db)
	v2handler.SetDraftService(ds)
	t.Cleanup(func() { v2handler.SetDraftService(nil) })
	pid := uuid.New().String()
	d, err := ds.Create("dhcp_pool", pid, 0,
		json.RawMessage(`{"start":"192.0.2.10","end":"192.0.2.50"}`), "alice")
	if err != nil {
		t.Fatal(err)
	}
	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/dhcp/pools/{id}": v2handler.PatchDHCPPool,
	})
	r := httptest.NewRequest(http.MethodPatch, "/api/v2/dhcp/pools/"+pid,
		bytes.NewBufferString(`{"end":"192.0.2.100"}`))
	r.Header.Set("X-Draft-Id", d.ID)
	r.Header.Set("X-Draft-If-Match", d.ETag())
	r.Header.Set("Idempotency-Key", "idem-key-patch-pool-001")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	updated, _ := ds.Get(d.ID)
	var content map[string]any
	_ = json.Unmarshal(updated.Content, &content)
	if content["end"] != "192.0.2.100" || content["start"] != "192.0.2.10" {
		t.Fatalf("content = %v", content)
	}
}
