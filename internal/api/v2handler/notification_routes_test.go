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

func routeEnv(t *testing.T) func() {
	t.Helper()
	db := newControlServices(t)
	prev := handler.SystemServices
	handler.SystemServices = &handler.SystemServiceContainer{DB: db}
	return func() { handler.SystemServices = prev }
}

func TestCreateNotificationRouteAndRefuseBadKind(t *testing.T) {
	defer routeEnv(t)()
	post := func(kind string) (int, []byte) {
		body, _ := json.Marshal(map[string]any{
			"name": "route-" + kind, "kind": kind,
			"destination": "https://example.test/hook", "enabled": true,
		})
		r := httptest.NewRequest(http.MethodPost, "/api/v2/system/notification-routes",
			bytes.NewReader(body))
		r.Header.Set("Idempotency-Key", "idem-key-route-"+kind+"-001")
		rec := httptest.NewRecorder()
		v2handler.CreateNotificationRoute(rec, r)
		return rec.Code, rec.Body.Bytes()
	}
	if status, body := post("carrier-pigeon"); status != http.StatusBadRequest {
		t.Fatalf("bad kind: status = %d, want 400; body = %s", status, body)
	}
	status, body := post("webhook")
	if status != http.StatusCreated {
		t.Fatalf("valid kind: status = %d, body = %s", status, body)
	}
	var nr v2handler.NotificationRoute
	if err := json.Unmarshal(body, &nr); err != nil {
		t.Fatal(err)
	}
	// Storing a definition is not proof of delivery (ADR-0019).
	if nr.Kind != "webhook" || !nr.Enabled || nr.ID == "" || nr.Revision != "1" {
		t.Fatalf("route = %+v", nr)
	}
}

func TestPatchNotificationRouteRequiresAtLeastOneField(t *testing.T) {
	defer routeEnv(t)()
	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/system/notification-routes/{id}": v2handler.PatchNotificationRoute,
	})
	r := httptest.NewRequest(http.MethodPatch,
		"/api/v2/system/notification-routes/"+uuid.New().String(),
		bytes.NewBufferString(`{}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body = %s", rec.Code, rec.Body.String())
	}
}
