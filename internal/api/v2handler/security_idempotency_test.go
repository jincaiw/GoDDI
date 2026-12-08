package v2handler_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/api/v2handler"
)

// A retried role creation must replay the same role, not create a duplicate.
// The unique name would reject the second insert, but the client would see a
// 409 conflict instead of the original 201 -- indistinguishable from a real
// name collision.
func TestCreateSecurityRoleReplaysAnIdenticalRetry(t *testing.T) {
	db := newControlServices(t)
	prev := handler.SystemServices
	handler.SystemServices = &handler.SystemServiceContainer{DB: db}
	t.Cleanup(func() { handler.SystemServices = prev })

	call := func() *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/api/v2/security/roles",
			bytes.NewBufferString(`{"name":"idem-role","permissions":[]}`))
		r.Header.Set("Idempotency-Key", "idem-key-role-replay-001")
		rec := httptest.NewRecorder()
		v2handler.CreateSecurityRole(rec, r)
		return rec
	}
	first := call()
	if first.Code != http.StatusCreated {
		t.Fatalf("first status = %d, body = %s", first.Code, first.Body.String())
	}
	second := call()
	if second.Code != http.StatusCreated {
		t.Fatalf("retry status = %d, body = %s", second.Code, second.Body.String())
	}
	if second.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatal("a retry was not marked as replayed")
	}
	var a, b v2handler.SecurityRole
	_ = json.Unmarshal(first.Body.Bytes(), &a)
	_ = json.Unmarshal(second.Body.Bytes(), &b)
	if a.ID != b.ID {
		t.Fatalf("retry created a second role: %s vs %s", a.ID, b.ID)
	}
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM roles WHERE name = 'idem-role'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("roles = %d, want 1", count)
	}
}

// A key reused with a different role name is a conflict.
func TestCreateSecurityRoleRefusesAConflictingKey(t *testing.T) {
	db := newControlServices(t)
	prev := handler.SystemServices
	handler.SystemServices = &handler.SystemServiceContainer{DB: db}
	t.Cleanup(func() { handler.SystemServices = prev })

	call := func(name string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{"name": name, "permissions": []string{}})
		r := httptest.NewRequest(http.MethodPost, "/api/v2/security/roles", bytes.NewReader(body))
		r.Header.Set("Idempotency-Key", "idem-key-role-conflict-001")
		rec := httptest.NewRecorder()
		v2handler.CreateSecurityRole(rec, r)
		return rec
	}
	if first := call("role-a"); first.Code != http.StatusCreated {
		t.Fatalf("first status = %d", first.Code)
	}
	conflict := call("role-b")
	if conflict.Code != http.StatusConflict {
		t.Fatalf("conflict status = %d, want 409; body = %s", conflict.Code, conflict.Body.String())
	}
	var problem struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(conflict.Body.Bytes(), &problem)
	if problem.Code != "IDEMPOTENCY_CONFLICT" {
		t.Fatalf("code = %q", problem.Code)
	}
}
