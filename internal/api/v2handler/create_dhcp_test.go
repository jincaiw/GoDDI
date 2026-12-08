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

func TestCreateDHCPOptionAppendsToDraft(t *testing.T) {
	db := newControlServices(t)
	ds := configdraft.New(db)
	v2handler.SetDraftService(ds)
	t.Cleanup(func() { v2handler.SetDraftService(nil) })
	d, err := ds.Create("dhcp_option", "options", 0, json.RawMessage(`[]`), "alice")
	if err != nil {
		t.Fatal(err)
	}

	body := `{"level":"scope","targetId":"` + uuid.New().String() +
		`","code":3,"encoding":"ipv4_list","value":"192.0.2.1","family":4}`
	r := httptest.NewRequest(http.MethodPost, "/api/v2/dhcp/options", bytes.NewBufferString(body))
	r.Header.Set("X-Draft-Id", d.ID)
	r.Header.Set("X-Draft-If-Match", d.ETag())
	r.Header.Set("Idempotency-Key", "idem-key-create-opt-001")
	rec := httptest.NewRecorder()
	v2handler.CreateDHCPOption(rec, r)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var created map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}

	dumpResponse(t, "postDhcpOptions", rec.Body.Bytes())
	if created["encoding"] != "ipv4_list" || created["family"] != float64(4) {
		t.Fatalf("created option = %v", created)
	}
	if len(created) != 8 {
		t.Fatalf("created option has %d properties, want 8: %v", len(created), created)
	}
}

// client_class is the product's name; the contract calls it "class". Storing
// the product name would produce a response that fails its own enum.
func TestCreateDHCPOptionRefusesProductLevel(t *testing.T) {
	newDraftWriteEnv(t)
	body := `{"level":"client_class","code":3,"encoding":"ipv4_list","value":"x","family":4}`
	r := httptest.NewRequest(http.MethodPost, "/api/v2/dhcp/options", bytes.NewBufferString(body))
	r.Header.Set("Idempotency-Key", "idem-key-create-opt-bad")
	rec := httptest.NewRecorder()
	v2handler.CreateDHCPOption(rec, r)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

func TestCreateDHCPReservationAppendsToDraft(t *testing.T) {
	db := newControlServices(t)
	ds := configdraft.New(db)
	v2handler.SetDraftService(ds)
	t.Cleanup(func() { v2handler.SetDraftService(nil) })
	d, err := ds.Create("dhcp_reservation", "reservations", 0, json.RawMessage(`[]`), "alice")
	if err != nil {
		t.Fatal(err)
	}

	sid := uuid.New().String()
	body, _ := json.Marshal(map[string]any{
		"scopeId": sid, "clientKey": "aa:bb:cc:00:00:01",
		"address": "192.0.2.10", "identityType": "mac",
	})
	r := httptest.NewRequest(http.MethodPost, "/api/v2/dhcp/reservations", bytes.NewReader(body))
	r.Header.Set("X-Draft-Id", d.ID)
	r.Header.Set("X-Draft-If-Match", d.ETag())
	r.Header.Set("Idempotency-Key", "idem-key-create-res-001")
	rec := httptest.NewRecorder()
	v2handler.CreateDHCPReservation(rec, r)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var created map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}

	dumpResponse(t, "postDhcpReservations", rec.Body.Bytes())
	if created["identityType"] != "mac" || created["scopeId"] != sid {
		t.Fatalf("created reservation = %v", created)
	}
	// The live table is untouched until publish.
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM dhcp_reservations`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("a live reservation was created: count = %d", count)
	}
}
