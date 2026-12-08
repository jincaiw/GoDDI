package v2handler_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/v2handler"
)

// A v2-created user is disabled and cannot authenticate until provision sets
// a real credential. The stored hash must never match a real password.
func TestCreateSecurityUserIsDisabledAndUnprovisionable(t *testing.T) {
	db := newControlServices(t)
	setSystemDB(t, db)
	rid := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO roles (id, name) VALUES (?, 'reader')`, rid); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]any{
		"username": "alice", "displayName": "Alice", "enabled": false,
		"roleIds": []string{rid},
	})
	r := httptest.NewRequest(http.MethodPost, "/api/v2/security/users", bytes.NewReader(body))
	r.Header.Set("Idempotency-Key", "idem-key-create-user-001")
	rec := httptest.NewRecorder()
	v2handler.CreateSecurityUser(rec, r)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var u v2handler.SecurityUser
	if err := json.Unmarshal(rec.Body.Bytes(), &u); err != nil {
		t.Fatal(err)
	}

	dumpResponse(t, "postSecurityUsers", rec.Body.Bytes())
	if u.Enabled || len(u.RoleIDs) != 1 {
		t.Fatalf("user = %+v, want disabled with one role", u)
	}
	var stored string
	if err := db.QueryRow(`SELECT password_hash FROM users WHERE id = ?`, u.ID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored == "" || stored[0] == '$' {
		t.Fatalf("a guessable/real hash was stored: %q", stored)
	}
}

// enabled=true is forbidden by the contract's const:false. Accepting it would
// create an enabled account with no usable credential.
func TestCreateSecurityUserRefusesEnabled(t *testing.T) {
	db := newControlServices(t)
	setSystemDB(t, db)
	body := `{"username":"alice","displayName":"Alice","enabled":true,"roleIds":[]}`
	r := httptest.NewRequest(http.MethodPost, "/api/v2/security/users", bytes.NewBufferString(body))
	r.Header.Set("Idempotency-Key", "idem-key-create-user-bad")
	rec := httptest.NewRecorder()
	v2handler.CreateSecurityUser(rec, r)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422", rec.Code)
	}
}

// A grant to a nonexistent role is refused, not silently dropped.
func TestCreateSecurityUserRefusesUnknownRole(t *testing.T) {
	db := newControlServices(t)
	setSystemDB(t, db)
	body, _ := json.Marshal(map[string]any{
		"username": "bob", "displayName": "Bob", "enabled": false,
		"roleIds": []string{uuid.New().String()},
	})
	r := httptest.NewRequest(http.MethodPost, "/api/v2/security/users", bytes.NewReader(body))
	r.Header.Set("Idempotency-Key", "idem-key-create-user-badrole")
	rec := httptest.NewRecorder()
	v2handler.CreateSecurityUser(rec, r)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM users WHERE username = 'bob'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatal("a user was created despite an unknown role")
	}
}
