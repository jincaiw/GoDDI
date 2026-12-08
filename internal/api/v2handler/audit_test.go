package v2handler_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/api/v2handler"
	"github.com/jincaiw/GoDDI/internal/audit"
)

// Only entries with a real chain hash are reported. A row written before the
// chain existed has no hash and must not get a fabricated one.
func TestListAuditEventsUsesTheRealHash(t *testing.T) {
	db := newControlServices(t)
	am := audit.NewAuditManager(db)
	if err := am.Log(audit.LogEntry{
		UserID: "u1", Username: "alice", Action: "dns.zone.create",
		ResourceType: "dns", ResourceID: "zone-1", Success: true,
	}); err != nil {
		t.Fatal(err)
	}
	// A legacy row with no hash.
	if _, err := db.Exec(`INSERT INTO audit_logs (id, username, action, resource_type, success)
		VALUES ('11111111-2222-3333-4444-555555555555', 'bob', 'legacy', 'dns', 1)`); err != nil {
		t.Fatal(err)
	}
	previous := handler.SystemServices
	handler.SystemServices = &handler.SystemServiceContainer{DB: db}
	t.Cleanup(func() { handler.SystemServices = previous })

	rec := httptest.NewRecorder()
	v2handler.ListAuditEvents(rec, httptest.NewRequest(http.MethodGet, "/api/v2/audit/events", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Items []v2handler.AuditEvent `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}

	dumpResponse(t, "getAuditEvents", rec.Body.Bytes())
	if len(body.Items) != 1 {
		t.Fatalf("items = %d, want only the row with a real hash", len(body.Items))
	}
	e := body.Items[0]
	if e.Actor != "alice" || e.Action != "dns.zone.create" || e.Result != "success" {
		t.Fatalf("event = %+v", e)
	}
	if len(e.Hash) != 64 {
		t.Fatalf("hash = %q, want a chain hash", e.Hash)
	}
	if e.ObjectID != "zone-1" {
		t.Fatalf("objectId = %q", e.ObjectID)
	}
}
