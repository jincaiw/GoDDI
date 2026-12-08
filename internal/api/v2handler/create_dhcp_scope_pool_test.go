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

func TestCreateDHCPScopeAppendsToDraft(t *testing.T) {
	db := newControlServices(t)
	ds := configdraft.New(db)
	v2handler.SetDraftService(ds)
	t.Cleanup(func() { v2handler.SetDraftService(nil) })
	d, err := ds.Create("dhcp_scope", "scopes", 0, json.RawMessage(`[]`), "alice")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]any{
		"subnetId": uuid.New().String(), "name": "s1",
		"leaseSeconds": 3600, "enabled": true, "ddnsMode": "server",
	})
	r := httptest.NewRequest(http.MethodPost, "/api/v2/dhcp/scopes", bytes.NewReader(body))
	r.Header.Set("X-Draft-Id", d.ID)
	r.Header.Set("X-Draft-If-Match", d.ETag())
	r.Header.Set("Idempotency-Key", "idem-key-create-scope-001")
	rec := httptest.NewRecorder()
	v2handler.CreateDHCPScope(rec, r)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var created map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &created)

	dumpResponse(t, "postDhcpScopes", rec.Body.Bytes())
	if created["leaseSeconds"] != float64(3600) || created["ddnsMode"] != "server" {
		t.Fatalf("created scope = %v", created)
	}
}

func TestCreateDHCPScopeRejectsShortLease(t *testing.T) {
	newDraftWriteEnv(t)
	body, _ := json.Marshal(map[string]any{
		"subnetId": uuid.New().String(), "name": "s",
		"leaseSeconds": 60, "enabled": true,
	})
	r := httptest.NewRequest(http.MethodPost, "/api/v2/dhcp/scopes", bytes.NewReader(body))
	r.Header.Set("Idempotency-Key", "idem-key-create-scope-bad")
	rec := httptest.NewRecorder()
	v2handler.CreateDHCPScope(rec, r)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

func TestCreateDHCPPoolAppendsToDraft(t *testing.T) {
	db := newControlServices(t)
	ds := configdraft.New(db)
	v2handler.SetDraftService(ds)
	t.Cleanup(func() { v2handler.SetDraftService(nil) })
	d, err := ds.Create("dhcp_pool", "pools", 0, json.RawMessage(`[]`), "alice")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]any{
		"scopeId": uuid.New().String(), "start": "192.0.2.10",
		"end": "192.0.2.100", "enabled": true, "kind": "address",
	})
	r := httptest.NewRequest(http.MethodPost, "/api/v2/dhcp/pools", bytes.NewReader(body))
	r.Header.Set("X-Draft-Id", d.ID)
	r.Header.Set("X-Draft-If-Match", d.ETag())
	r.Header.Set("Idempotency-Key", "idem-key-create-pool-001")
	rec := httptest.NewRecorder()
	v2handler.CreateDHCPPool(rec, r)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var created map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created["start"] != "192.0.2.10" || created["end"] != "192.0.2.100" {
		t.Fatalf("created pool = %v", created)
	}
	dumpResponse(t, "postDhcpPools", rec.Body.Bytes())
}

// prefix_delegation without a prefix length is rejected: the contract's allOf
// requires it, and publishing without it would produce an unusable pool.
func TestCreateDHCPPoolRequiresDelegatedLength(t *testing.T) {
	newDraftWriteEnv(t)
	body, _ := json.Marshal(map[string]any{
		"scopeId": uuid.New().String(), "start": "2001:db8::10",
		"end": "2001:db8::ff", "enabled": true, "kind": "prefix_delegation",
	})
	r := httptest.NewRequest(http.MethodPost, "/api/v2/dhcp/pools", bytes.NewReader(body))
	r.Header.Set("Idempotency-Key", "idem-key-create-pool-bad")
	rec := httptest.NewRecorder()
	v2handler.CreateDHCPPool(rec, r)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}
