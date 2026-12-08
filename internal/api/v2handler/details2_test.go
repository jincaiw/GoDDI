package v2handler_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/api/v2handler"
	"github.com/jincaiw/GoDDI/internal/audit"
)

func TestSecurityUserDetail(t *testing.T) {
	db := newControlServices(t)
	previous := handler.SystemServices
	handler.SystemServices = &handler.SystemServiceContainer{DB: db}
	t.Cleanup(func() { handler.SystemServices = previous })

	uid, rid := uuid.New().String(), uuid.New().String()
	if _, err := db.Exec(`INSERT INTO roles (id, name) VALUES (?, 'reader')`, rid); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO users (id, username, password_hash, display_name, enabled)
		VALUES (?, 'alice', 'h', 'Alice', 1)`, uid); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO user_roles (user_id, role_id) VALUES (?, ?)`, uid, rid); err != nil {
		t.Fatal(err)
	}
	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/security/users/{id}": v2handler.GetSecurityUser,
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, chiReq("/api/v2/security/users/"+uid))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var u v2handler.SecurityUser
	if err := json.Unmarshal(rec.Body.Bytes(), &u); err != nil {
		t.Fatal(err)
	}

	dumpResponse(t, "getSecurityUsersId", rec.Body.Bytes())
	if u.Username != "alice" || len(u.RoleIDs) != 1 || u.RoleIDs[0] != rid {
		t.Fatalf("user = %+v", u)
	}
}

func TestSecurityRoleDetail(t *testing.T) {
	db := newControlServices(t)
	previous := handler.SystemServices
	handler.SystemServices = &handler.SystemServiceContainer{DB: db}
	t.Cleanup(func() { handler.SystemServices = previous })

	rid, pid := uuid.New().String(), uuid.New().String()
	if _, err := db.Exec(`INSERT INTO roles (id, name) VALUES (?, 'reader')`, rid); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO permissions (id, resource, action) VALUES (?, 'dns', 'read')`, pid); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO role_permissions (role_id, permission_id) VALUES (?, ?)`, rid, pid); err != nil {
		t.Fatal(err)
	}
	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/security/roles/{id}": v2handler.GetSecurityRole,
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, chiReq("/api/v2/security/roles/"+rid))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var role v2handler.SecurityRole
	if err := json.Unmarshal(rec.Body.Bytes(), &role); err != nil {
		t.Fatal(err)
	}

	dumpResponse(t, "getSecurityRolesId", rec.Body.Bytes())
	if role.Name != "reader" || len(role.Permissions) != 1 || role.Permissions[0] != "dns:read" {
		t.Fatalf("role = %+v", role)
	}
}

// An event that predates the hash chain is not found rather than returned with
// a recomputed hash, which would not be the recorded integrity link.
func TestAuditEventWithoutAHashIsNotFound(t *testing.T) {
	db := newControlServices(t)
	previous := handler.SystemServices
	handler.SystemServices = &handler.SystemServiceContainer{DB: db}
	t.Cleanup(func() { handler.SystemServices = previous })

	legacy := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO audit_logs (id, username, action, resource_type, success)
		VALUES (?, 'bob', 'legacy', 'dns', 1)`, legacy); err != nil {
		t.Fatal(err)
	}
	am := audit.NewAuditManager(db)
	if err := am.Log(audit.LogEntry{Username: "alice", Action: "new", ResourceType: "dns", Success: true}); err != nil {
		t.Fatal(err)
	}
	var hashed string
	if err := db.QueryRow(`SELECT id FROM audit_logs WHERE entry_hash IS NOT NULL LIMIT 1`).Scan(&hashed); err != nil {
		t.Fatal(err)
	}

	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/audit/events/{id}": v2handler.GetAuditEvent,
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, chiReq("/api/v2/audit/events/"+legacy))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("legacy event status = %d, want 404", rec.Code)
	}
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, chiReq("/api/v2/audit/events/"+hashed))
	if rec2.Code != http.StatusOK {
		t.Fatalf("hashed event status = %d, body = %s", rec2.Code, rec2.Body.String())
	}
	var e v2handler.AuditEvent
	if err := json.Unmarshal(rec2.Body.Bytes(), &e); err != nil {
		t.Fatal(err)
	}

	dumpResponse(t, "getAuditEventsId", rec2.Body.Bytes())
	if len(e.Hash) != 64 || e.Result != "success" {
		t.Fatalf("event = %+v", e)
	}
}

// A lease in a state the contract does not represent is not found rather than
// mislabelled.
func TestLeaseDetailRefusesAnUnrepresentedState(t *testing.T) {
	db := newControlServices(t)
	v2handler.SetEpochReader(func() int64 { return 3 })
	t.Cleanup(func() { v2handler.SetEpochReader(nil) })
	scopeID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO dhcp_scopes (id, name, subnet, start_ip, end_ip)
		VALUES (?, 's', '192.0.2.0/24', '192.0.2.10', '192.0.2.20')`, scopeID); err != nil {
		t.Fatal(err)
	}
	conflictID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO dhcp_leases
		(id, scope_id, ip_address, mac_address, lease_start, lease_end, status, last_seen)
		VALUES (?, ?, '192.0.2.10', 'aa:bb:cc:00:00:01', '2026-01-01T00:00:00Z', '2027-01-01T00:00:00Z', 'conflict', '2026-01-01T00:00:00Z')`,
		conflictID, scopeID); err != nil {
		t.Fatal(err)
	}
	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/dhcp/leases/{id}": v2handler.GetDHCPLease,
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, chiReq("/api/v2/dhcp/leases/"+conflictID))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("conflict lease status = %d, want 404", rec.Code)
	}
}
