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

func TestCreateDNSRecordAppendsToDraft(t *testing.T) {
	db := newControlServices(t)
	zid := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO dns_zones (id, name, type, soa_mname, soa_rname, serial)
		VALUES (?, 'example.', 'primary', 'ns.example.', 'host.example.', 1)`, zid); err != nil {
		t.Fatal(err)
	}
	ds := configdraft.New(db)
	v2handler.SetDraftService(ds)
	t.Cleanup(func() { v2handler.SetDraftService(nil) })
	d, err := ds.Create("dns_records", zid, 0, json.RawMessage(`[]`), "alice")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]any{
		"zoneId": zid, "name": "www.example.", "rrtype": "A",
		"ttl": 300, "rdata": "192.0.2.10",
	})
	r := httptest.NewRequest(http.MethodPost, "/api/v2/dns/records", bytes.NewReader(body))
	r.Header.Set("X-Draft-Id", d.ID)
	r.Header.Set("X-Draft-If-Match", d.ETag())
	r.Header.Set("Idempotency-Key", "idem-key-create-record-001")
	rec := httptest.NewRecorder()
	v2handler.CreateDNSRecord(rec, r)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var created map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}

	dumpResponse(t, "postDnsRecords", rec.Body.Bytes())
	if created["rrtype"] != "A" || created["rdata"] != "192.0.2.10" {
		t.Fatalf("created record = %v", created)
	}
	if _, ok := created["rrtypeCode"]; ok {
		t.Fatalf("rrtypeCode must be absent for A: %v", created)
	}
	// Live table untouched.
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM dns_records`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("a live record was created: count = %d", count)
	}
}

// OTHER requires rrtypeCode; without it the published record would have no
// usable wire type.
func TestCreateDNSRecordOtherRequiresCode(t *testing.T) {
	db := newControlServices(t)
	zid := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO dns_zones (id, name, type, soa_mname, soa_rname, serial)
		VALUES (?, 'example.', 'primary', 'ns.example.', 'host.example.', 1)`, zid); err != nil {
		t.Fatal(err)
	}
	newDraftWriteEnv(t)
	body, _ := json.Marshal(map[string]any{
		"zoneId": zid, "name": "x.example.", "rrtype": "OTHER",
		"ttl": 300, "rdata": `\# 1 01`,
	})
	r := httptest.NewRequest(http.MethodPost, "/api/v2/dns/records", bytes.NewReader(body))
	r.Header.Set("Idempotency-Key", "idem-key-create-record-bad")
	rec := httptest.NewRecorder()
	v2handler.CreateDNSRecord(rec, r)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}
