package v2handler_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/api/v2handler"
)

func classEnv(t *testing.T) func() {
	t.Helper()
	db := newControlServices(t)
	prev := handler.DHCPServices
	handler.DHCPServices = &handler.DHCPServiceContainer{DB: db}
	return func() { handler.DHCPServices = prev }
}

func TestCreateDHCPClassStoresAnOpaqueExpression(t *testing.T) {
	defer classEnv(t)()
	body, _ := json.Marshal(map[string]any{
		"name": "vendor-a", "matchExpression": `option82.circuit-id == "A"`, "priority": 10,
	})
	r := httptest.NewRequest(http.MethodPost, "/api/v2/dhcp/classes", bytes.NewReader(body))
	r.Header.Set("Idempotency-Key", "idem-key-class-001")
	rec := httptest.NewRecorder()
	v2handler.CreateDHCPClass(rec, r)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var c v2handler.DHCPClass
	if err := json.Unmarshal(rec.Body.Bytes(), &c); err != nil {
		t.Fatal(err)
	}
	if c.Name != "vendor-a" || c.Priority != 10 || c.Revision != "1" {
		t.Fatalf("class = %+v", c)
	}
	// The expression is stored verbatim: this build does not interpret it, and
	// rewriting it would make the stored definition differ from what was sent.
	if c.MatchExpression != `option82.circuit-id == "A"` {
		t.Fatalf("matchExpression = %q", c.MatchExpression)
	}
}

func TestCreateDHCPClassRefusesAnEmptyExpression(t *testing.T) {
	defer classEnv(t)()
	body, _ := json.Marshal(map[string]any{"name": "empty", "matchExpression": "", "priority": 0})
	r := httptest.NewRequest(http.MethodPost, "/api/v2/dhcp/classes", bytes.NewReader(body))
	r.Header.Set("Idempotency-Key", "idem-key-class-002")
	rec := httptest.NewRecorder()
	v2handler.CreateDHCPClass(rec, r)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body = %s", rec.Code, rec.Body.String())
	}
}

func TestPatchDHCPClassAdvancesTheRevision(t *testing.T) {
	defer classEnv(t)()
	body, _ := json.Marshal(map[string]any{
		"name": "patched", "matchExpression": "x", "priority": 1,
	})
	r := httptest.NewRequest(http.MethodPost, "/api/v2/dhcp/classes", bytes.NewReader(body))
	r.Header.Set("Idempotency-Key", "idem-key-class-003")
	rec := httptest.NewRecorder()
	v2handler.CreateDHCPClass(rec, r)
	var created v2handler.DHCPClass
	_ = json.Unmarshal(rec.Body.Bytes(), &created)

	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/dhcp/classes/{id}": v2handler.PatchDHCPClass,
	})
	// Only priority is sent: an omitted field keeps its value.
	patch := httptest.NewRequest(http.MethodPatch, "/api/v2/dhcp/classes/"+created.ID,
		bytes.NewBufferString(`{"priority":42}`))
	prec := httptest.NewRecorder()
	h.ServeHTTP(prec, patch)
	if prec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", prec.Code, prec.Body.String())
	}
	var patched v2handler.DHCPClass
	_ = json.Unmarshal(prec.Body.Bytes(), &patched)
	if patched.Priority != 42 {
		t.Fatalf("priority = %d, want 42", patched.Priority)
	}
	if patched.Name != "patched" || patched.MatchExpression != "x" {
		t.Fatalf("an omitted field was not preserved: %+v", patched)
	}
	if patched.Revision != "2" {
		t.Fatalf("revision = %q, want 2", patched.Revision)
	}
}

func TestDeleteDHCPClassRefusesAnUnknownID(t *testing.T) {
	defer classEnv(t)()
	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/dhcp/classes/{id}": v2handler.DeleteDHCPClass,
	})
	r := httptest.NewRequest(http.MethodDelete, "/api/v2/dhcp/classes/"+uuid.New().String(), nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}
