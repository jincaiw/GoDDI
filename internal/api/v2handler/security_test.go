package v2handler_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/api/v2handler"
)

func TestListSecurityUsersIncludesRoleIdsAndContractShape(t *testing.T) {
	db := newControlServices(t)
	previous := handler.SystemServices
	handler.SystemServices = &handler.SystemServiceContainer{DB: db}
	t.Cleanup(func() { handler.SystemServices = previous })

	uid, rid := uuid.New().String(), uuid.New().String()
	if _, err := db.Exec(`INSERT INTO roles (id, name) VALUES (?, 'reader')`, rid); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO users (id, username, password_hash, display_name, enabled)
		VALUES (?, 'alice', 'hash', 'Alice', 1)`, uid); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO user_roles (user_id, role_id) VALUES (?, ?)`, uid, rid); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	v2handler.ListSecurityUsers(rec, httptest.NewRequest(http.MethodGet, "/api/v2/security/users", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Items []v2handler.SecurityUser `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}

	dumpResponse(t, "getSecurityUsers", rec.Body.Bytes())
	if len(body.Items) != 1 {
		t.Fatalf("items = %d, want 1", len(body.Items))
	}
	it := body.Items[0]
	if it.Username != "alice" || it.DisplayName != "Alice" || !it.Enabled {
		t.Fatalf("user = %+v", it)
	}
	if len(it.RoleIDs) != 1 || it.RoleIDs[0] != rid {
		t.Fatalf("roleIds = %v, want the real role id", it.RoleIDs)
	}
}

func TestListSecurityRolesComposesPermissions(t *testing.T) {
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

	rec := httptest.NewRecorder()
	v2handler.ListSecurityRoles(rec, httptest.NewRequest(http.MethodGet, "/api/v2/security/roles", nil))
	var body struct {
		Items []v2handler.SecurityRole `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}

	dumpResponse(t, "getSecurityRoles", rec.Body.Bytes())
	found := false
	for _, it := range body.Items {
		if it.ID == rid {
			found = true
			if len(it.Permissions) != 1 || it.Permissions[0] != "dns:read" {
				t.Fatalf("permissions = %v, want dns:read", it.Permissions)
			}
		}
	}
	if !found {
		t.Fatal("the seeded role was not listed")
	}
}

// A token with no expiry is left out: the contract requires an RFC 3339
// expiresAt with no null alternative, and inventing a far-future date would
// tell an operator the token expires when it never does.
func TestATokenWithoutExpiryIsLeftOut(t *testing.T) {
	db := newControlServices(t)
	previous := handler.SystemServices
	handler.SystemServices = &handler.SystemServiceContainer{DB: db}
	t.Cleanup(func() { handler.SystemServices = previous })

	uid := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO users (id, username, password_hash) VALUES (?, 'bob', 'h')`, uid); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO api_tokens (id, user_id, name, token_hash, token_prefix, expires_at)
		VALUES (?, ?, 'forever', 'hash', 'pref', NULL)`, uuid.New().String(), uid); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO api_tokens (id, user_id, name, token_hash, token_prefix, expires_at)
		VALUES (?, ?, 'expiring', 'hash2', 'pref2', '2027-01-01 00:00:00')`, uuid.New().String(), uid); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	v2handler.ListTokens(rec, httptest.NewRequest(http.MethodGet, "/api/v2/security/tokens", nil))
	var body struct {
		Items []v2handler.TokenInfo `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Items) != 1 {
		t.Fatalf("items = %d, want only the token with a real expiry", len(body.Items))
	}
	if body.Items[0].Label != "expiring" {
		t.Fatalf("token = %+v", body.Items[0])
	}
	if body.Items[0].SourceCidrs == nil || len(body.Items[0].SourceCidrs) != 0 {
		t.Fatalf("sourceCidrs = %v, want an empty array not a fabricated one", body.Items[0].SourceCidrs)
	}
}
