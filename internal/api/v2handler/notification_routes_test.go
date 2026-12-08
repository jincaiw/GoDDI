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

// patch/delete notification routes carry a resource If-Match: 428 without it,
// 412 when stale. The route model is a stored definition, so the CAS is the
// only thing protecting it from a lost update.
func TestNotificationRouteMutationsRequireResourceCAS(t *testing.T) {
	defer routeEnv(t)()
	body, _ := json.Marshal(map[string]any{
		"name": "cas-route", "kind": "webhook", "destination": "https://x", "enabled": true,
	})
	cr := httptest.NewRequest(http.MethodPost, "/api/v2/system/notification-routes",
		bytes.NewReader(body))
	cr.Header.Set("Idempotency-Key", "idem-key-route-cas-001")
	crec := httptest.NewRecorder()
	v2handler.CreateNotificationRoute(crec, cr)
	if crec.Code != http.StatusCreated {
		t.Fatalf("create status = %d, body = %s", crec.Code, crec.Body.String())
	}
	var nr v2handler.NotificationRoute
	if err := json.Unmarshal(crec.Body.Bytes(), &nr); err != nil {
		t.Fatal(err)
	}
	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/system/notification-routes/{id}": v2handler.PatchNotificationRoute,
	})
	do := func(ifMatch string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPatch, "/api/v2/system/notification-routes/"+nr.ID,
			bytes.NewBufferString(`{"destination":"https://y"}`))
		if ifMatch != "" {
			r.Header.Set("If-Match", ifMatch)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}
	if rec := do(""); rec.Code != http.StatusPreconditionRequired {
		t.Fatalf("missing If-Match: status = %d, want 428; body = %s", rec.Code, rec.Body.String())
	}
	if rec := do(`"r:999"`); rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("stale If-Match: status = %d, want 412; body = %s", rec.Code, rec.Body.String())
	}
	if rec := do(`"r:` + nr.Revision + `"`); rec.Code != http.StatusOK {
		t.Fatalf("matching If-Match: status = %d, body = %s", rec.Code, rec.Body.String())
	}
}
