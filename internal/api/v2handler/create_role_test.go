package v2handler_test

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/api/v2handler"
)

func setSystemDB(t *testing.T, db *sql.DB) {
	t.Helper()
	prev := handler.SystemServices
	handler.SystemServices = &handler.SystemServiceContainer{DB: db}
	t.Cleanup(func() { handler.SystemServices = prev })
}

func TestCreateSecurityRoleGrantsKnownPermissions(t *testing.T) {
	db := newControlServices(t)
	setSystemDB(t, db)
	if _, err := db.Exec(`INSERT INTO permissions (id, resource, action) VALUES (?, 'dns', 'read')`,
		uuid.New().String()); err != nil {
		t.Fatal(err)
	}
	body := `{"name":"reader","permissions":["dns:read"]}`
	r := httptest.NewRequest(http.MethodPost, "/api/v2/security/roles", bytes.NewBufferString(body))
	r.Header.Set("Idempotency-Key", "idem-key-create-role-001")
	rec := httptest.NewRecorder()
	v2handler.CreateSecurityRole(rec, r)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var role v2handler.SecurityRole
	if err := json.Unmarshal(rec.Body.Bytes(), &role); err != nil {
		t.Fatal(err)
	}

	dumpResponse(t, "postSecurityRoles", rec.Body.Bytes())
	if role.Name != "reader" || len(role.Permissions) != 1 || role.Permissions[0] != "dns:read" {
		t.Fatalf("role = %+v", role)
	}
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM role_permissions WHERE role_id = ?`, role.ID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("role_permissions = %d, want 1", count)
	}
}

// An unknown permission is refused rather than silently dropped: otherwise
// the operator believes the role grants access that it does not.
func TestCreateSecurityRoleRefusesUnknownPermission(t *testing.T) {
	db := newControlServices(t)
	setSystemDB(t, db)
	body := `{"name":"reader","permissions":["dns:admin"]}`
	r := httptest.NewRequest(http.MethodPost, "/api/v2/security/roles", bytes.NewBufferString(body))
	r.Header.Set("Idempotency-Key", "idem-key-create-role-bad")
	rec := httptest.NewRecorder()
	v2handler.CreateSecurityRole(rec, r)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM roles WHERE name = 'reader'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatal("a role was created even though a permission was unknown")
	}
}
