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

func TestCreateIPAMSubnetAppendsToDraft(t *testing.T) {
	db := newControlServices(t)
	ds := configdraft.New(db)
	v2handler.SetDraftService(ds)
	t.Cleanup(func() { v2handler.SetDraftService(nil) })
	d, err := ds.Create("ipam_subnet", "subnets", 0, json.RawMessage(`[]`), "alice")
	if err != nil {
		t.Fatal(err)
	}

	sid := uuid.New().String()
	body, _ := json.Marshal(map[string]any{
		"spaceId": sid, "cidr": "192.0.2.0/24", "name": "s1", "container": false,
	})
	r := httptest.NewRequest(http.MethodPost, "/api/v2/ipam/subnets", bytes.NewReader(body))
	r.Header.Set("X-Draft-Id", d.ID)
	r.Header.Set("X-Draft-If-Match", d.ETag())
	r.Header.Set("Idempotency-Key", "idem-key-create-subnet-001")
	rec := httptest.NewRecorder()
	v2handler.CreateIPAMSubnet(rec, r)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var created map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}

	dumpResponse(t, "postIpamSubnets", rec.Body.Bytes())
	if created["cidr"] != "192.0.2.0/24" || created["container"] != false {
		t.Fatalf("created subnet = %v", created)
	}
	if len(created) != 6 {
		t.Fatalf("created subnet has %d properties, want 6: %v", len(created), created)
	}
	// The live subnet table is untouched.
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM ipam_subnets`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("a live subnet was created: count = %d", count)
	}
}

func TestCreateIPAMSubnetRejectsInvalidCIDR(t *testing.T) {
	newDraftWriteEnv(t)
	body, _ := json.Marshal(map[string]any{
		"spaceId": uuid.New().String(), "cidr": "not-a-cidr", "name": "s", "container": false,
	})
	r := httptest.NewRequest(http.MethodPost, "/api/v2/ipam/subnets", bytes.NewReader(body))
	r.Header.Set("Idempotency-Key", "idem-key-create-subnet-bad")
	rec := httptest.NewRecorder()
	v2handler.CreateIPAMSubnet(rec, r)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}
