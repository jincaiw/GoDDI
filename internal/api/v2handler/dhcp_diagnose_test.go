package v2handler_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/api/v2handler"
	"github.com/jincaiw/GoDDI/internal/dhcp/lease"
)

func TestDiagnoseDHCPReportsLocalFactsWithoutClaimingRelayVerified(t *testing.T) {
	db := newControlServices(t)
	previous := handler.DHCPServices
	t.Cleanup(func() { handler.DHCPServices = previous })
	handler.DHCPServices = &handler.DHCPServiceContainer{DB: db, ActiveLeaseDB: db, LeaseMgr: lease.NewManager(db)}
	sid := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO dhcp_scopes (id, name, subnet, start_ip, end_ip)
		VALUES (?, 'scope-a', '192.0.2.0/24', '192.0.2.10', '192.0.2.50')`, sid); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO dhcp_leases
		(id, scope_id, ip_address, mac_address, lease_start, lease_end, status, last_seen)
		VALUES (?, ?, '192.0.2.10', 'aa:bb:cc:00:00:01', datetime('now'),
		        datetime('now','+1 hour'), 'active', datetime('now'))`,
		uuid.New().String(), sid); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]string{
		"scopeId": sid, "relayAddress": "192.0.2.1",
	})
	r := httptest.NewRequest(http.MethodPost, "/api/v2/dhcp/diagnose", bytes.NewReader(body))
	r.Header.Set("Idempotency-Key", "idem-key-diagnose-dhcp-001")
	rec := httptest.NewRecorder()
	v2handler.DiagnoseDHCP(rec, r)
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
	if out.RequestID != "idem-key-diagnose-dhcp-001" {
		t.Fatalf("requestId = %q", out.RequestID)
	}
	joined := strings.Join(out.Details, " | ")
	if !strings.Contains(joined, "1 active lease(s)") {
		t.Fatalf("details = %s", joined)
	}
	if !strings.Contains(joined, "192.0.2.0/24") {
		t.Fatalf("subnet missing: %s", joined)
	}
	if !strings.Contains(joined, "nothing was verified about the relay") {
		t.Fatalf("the diagnostic claimed relay verification: %s", joined)
	}
	if !strings.Contains(out.Summary, "relay not verified") {
		t.Fatalf("summary = %q", out.Summary)
	}
	dumpResponse(t, "postDhcpDiagnose", rec.Body.Bytes())

	// The same row in a replica is not evidence about the live count.
	handler.DHCPServices.LeasesAreReplica = true
	r = httptest.NewRequest(http.MethodPost, "/api/v2/dhcp/diagnose", bytes.NewReader(body))
	r.Header.Set("Idempotency-Key", "idem-key-diagnose-dhcp-replica")
	rec = httptest.NewRecorder()
	v2handler.DiagnoseDHCP(rec, r)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "current active lease count unknown") || strings.Contains(rec.Body.String(), "1 active lease(s)") {
		t.Fatalf("replica diagnostic: %d %s", rec.Code, rec.Body)
	}
}

func TestDiagnoseDHCPRefusesUnknownScope(t *testing.T) {
	newControlServices(t)
	body, _ := json.Marshal(map[string]string{
		"scopeId": uuid.New().String(), "relayAddress": "192.0.2.1",
	})
	r := httptest.NewRequest(http.MethodPost, "/api/v2/dhcp/diagnose", bytes.NewReader(body))
	r.Header.Set("Idempotency-Key", "idem-key-diagnose-dhcp-bad")
	rec := httptest.NewRecorder()
	v2handler.DiagnoseDHCP(rec, r)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}
