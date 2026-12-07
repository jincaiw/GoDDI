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

func TestCreateDNSViewAppendsToDraft(t *testing.T) {
	db := newControlServices(t)
	ds := configdraft.New(db)
	v2handler.SetDraftService(ds)
	t.Cleanup(func() { v2handler.SetDraftService(nil) })
	d, err := ds.Create("dns_view", "views", 0, json.RawMessage(`[]`), "alice")
	if err != nil {
		t.Fatal(err)
	}

	body := `{"name":"internal","sourceCidrs":["192.0.2.0/24"],"priority":10}`
	r := httptest.NewRequest(http.MethodPost, "/api/v2/dns/views", bytes.NewBufferString(body))
	r.Header.Set("X-Draft-Id", d.ID)
	r.Header.Set("X-Draft-If-Match", d.ETag())
	r.Header.Set("Idempotency-Key", "idem-key-create-view-001")
	rec := httptest.NewRecorder()
	v2handler.CreateDNSView(rec, r)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var created map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if _, ok := created["sourceCidrs"]; !ok {
		t.Fatalf("created view = %v", created)
	}
	if len(created) != 5 {
		t.Fatalf("created view has %d properties, want 5: %v", len(created), created)
	}
	updated, _ := ds.Get(d.ID)
	var items []map[string]any
	_ = json.Unmarshal(updated.Content, &items)
	if len(items) != 1 {
		t.Fatalf("draft content = %v", items)
	}
}

// An unusable CIDR is refused at write time, not silently ignored by the
// resolver after publish.
func TestCreateDNSViewRejectsAnInvalidCIDR(t *testing.T) {
	newDraftWriteEnv(t)
	body := `{"name":"bad","sourceCidrs":["not-a-cidr"],"priority":0}`
	r := httptest.NewRequest(http.MethodPost, "/api/v2/dns/views", bytes.NewBufferString(body))
	r.Header.Set("Idempotency-Key", "idem-key-create-view-bad")
	rec := httptest.NewRecorder()
	v2handler.CreateDNSView(rec, r)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

func TestCreateIPAMAddressAppendsToDraft(t *testing.T) {
	db := newControlServices(t)
	ds := configdraft.New(db)
	v2handler.SetDraftService(ds)
	t.Cleanup(func() { v2handler.SetDraftService(nil) })
	sid := uuid.New().String()
	d, err := ds.Create("ipam_address", "addresses", 0, json.RawMessage(`[]`), "alice")
	if err != nil {
		t.Fatal(err)
	}

	body, _ := json.Marshal(map[string]any{
		"subnetId": sid, "address": "192.0.2.10", "plan": "reserved",
	})
	r := httptest.NewRequest(http.MethodPost, "/api/v2/ipam/addresses", bytes.NewReader(body))
	r.Header.Set("X-Draft-Id", d.ID)
	r.Header.Set("X-Draft-If-Match", d.ETag())
	r.Header.Set("Idempotency-Key", "idem-key-create-addr-001")
	rec := httptest.NewRecorder()
	v2handler.CreateIPAMAddress(rec, r)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var created map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created["plan"] != "reserved" || created["subnetId"] != sid {
		t.Fatalf("created address = %v", created)
	}
	if len(created) != 5 {
		t.Fatalf("created address has %d properties, want 5: %v", len(created), created)
	}
}

// plan is the contract's vocabulary, not the product's status vocabulary. A
// product status like "dhcp" is refused here rather than stored and hidden.
func TestCreateIPAMAddressRefusesProductStatus(t *testing.T) {
	newDraftWriteEnv(t)
	sid := uuid.New().String()
	body, _ := json.Marshal(map[string]any{
		"subnetId": sid, "address": "192.0.2.10", "plan": "dhcp",
	})
	r := httptest.NewRequest(http.MethodPost, "/api/v2/ipam/addresses", bytes.NewReader(body))
	r.Header.Set("Idempotency-Key", "idem-key-create-addr-bad")
	rec := httptest.NewRecorder()
	v2handler.CreateIPAMAddress(rec, r)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}
