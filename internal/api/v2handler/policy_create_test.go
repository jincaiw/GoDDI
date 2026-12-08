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

// Creating a policy appends to a draft's change set. It does not create a live
// policy and apply_lists is refused because it has no v2 representation.
func TestCreateDNSPolicyAppendsToDraft(t *testing.T) {
	db := newControlServices(t)
	ds := configdraft.New(db)
	v2handler.SetDraftService(ds)
	t.Cleanup(func() { v2handler.SetDraftService(nil) })

	d, err := ds.Create("dns_policy", "policies", 0, json.RawMessage(`[]`), "alice")
	if err != nil {
		t.Fatal(err)
	}

	body := `{"name":"p1","pattern":"192.0.2.0/24","action":"allow","priority":1,"enabled":true}`
	r := httptest.NewRequest(http.MethodPost, "/api/v2/dns/policies", bytes.NewBufferString(body))
	r.Header.Set("X-Draft-Id", d.ID)
	r.Header.Set("X-Draft-If-Match", d.ETag())
	r.Header.Set("Idempotency-Key", "idem-key-create-policy-001")
	rec := httptest.NewRecorder()
	v2handler.CreateDNSPolicy(rec, r)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var created map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}

	dumpResponse(t, "postDnsPolicies", rec.Body.Bytes())
	for _, k := range []string{"id", "name", "pattern", "action", "priority", "enabled", "revision"} {
		if _, ok := created[k]; !ok {
			t.Fatalf("created policy is missing %q: %v", k, created)
		}
	}
	if len(created) != 7 {
		t.Fatalf("created policy has %d properties, want 7: %v", len(created), created)
	}
	if _, err := uuid.Parse(created["id"].(string)); err != nil {
		t.Fatalf("id is not a UUID: %v", created["id"])
	}
	if rec.Header().Get("X-Draft-ETag") == d.ETag() {
		t.Fatal("the draft version did not advance")
	}
	updated, _ := ds.Get(d.ID)
	var items []map[string]any
	if err := json.Unmarshal(updated.Content, &items); err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0]["name"] != "p1" {
		t.Fatalf("draft content = %v", items)
	}
	// The live policy table was never touched: no active policy was created.
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM dns_client_policies`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("a live policy was created: count = %d", count)
	}
}

func TestCreateDNSPolicyRefusesApplyLists(t *testing.T) {
	newDraftWriteEnv(t)
	db := newControlServices(t)
	_ = db
	body := `{"name":"p1","pattern":"192.0.2.0/24","action":"apply_lists","priority":1,"enabled":true}`
	r := httptest.NewRequest(http.MethodPost, "/api/v2/dns/policies", bytes.NewBufferString(body))
	r.Header.Set("Idempotency-Key", "idem-key-create-policy-bad")
	rec := httptest.NewRecorder()
	v2handler.CreateDNSPolicy(rec, r)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}
