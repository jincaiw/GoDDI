package v2handler_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/v2handler"
)

func TestDiagnoseDNSReportsRealLocalRecords(t *testing.T) {
	db := newControlServices(t)
	vid, zid := uuid.New().String(), uuid.New().String()
	if _, err := db.Exec(`INSERT INTO dns_views (id, name, source_cidrs) VALUES (?, 'v', '[]')`, vid); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO dns_zones (id, name, type, view_id, soa_mname, soa_rname, serial)
		VALUES (?, 'example.', 'primary', ?, 'ns.example.', 'host.example.', 1)`, zid, vid); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO dns_records (id, zone_id, name, type, value, ttl)
		VALUES (?, ?, 'www.example.', 'A', '192.0.2.10', 300)`, uuid.New().String(), zid); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]string{
		"name": "www.example", "rrtype": "A", "viewId": vid,
	})
	r := httptest.NewRequest(http.MethodPost, "/api/v2/dns/diagnose", bytes.NewReader(body))
	r.Header.Set("Idempotency-Key", "idem-key-diagnose-001")
	rec := httptest.NewRecorder()
	v2handler.DiagnoseDNS(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var out struct {
		RequestID string   `json:"requestId"`
		Summary   string   `json:"summary"`
		Details   []string `json:"details"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.RequestID != "idem-key-diagnose-001" || len(out.Details) != 1 {
		t.Fatalf("diagnostic = %+v", out)
	}
	if !strings.Contains(out.Details[0], "192.0.2.10") {
		t.Fatalf("detail = %q", out.Details[0])
	}
	if !strings.Contains(out.Summary, "1 local authoritative") {
		t.Fatalf("summary = %q", out.Summary)
	}
	dumpResponse(t, "postDnsDiagnose", rec.Body.Bytes())
}

// A view that does not exist is refused: a visibility diagnostic against a
// nonexistent view would report a result nobody can use.
func TestDiagnoseDNSRefusesUnknownView(t *testing.T) {
	newControlServices(t)
	body, _ := json.Marshal(map[string]string{
		"name": "www.example", "rrtype": "A", "viewId": uuid.New().String(),
	})
	r := httptest.NewRequest(http.MethodPost, "/api/v2/dns/diagnose", bytes.NewReader(body))
	r.Header.Set("Idempotency-Key", "idem-key-diagnose-bad")
	rec := httptest.NewRecorder()
	v2handler.DiagnoseDNS(rec, r)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}
