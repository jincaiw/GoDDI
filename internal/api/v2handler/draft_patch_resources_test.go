package v2handler_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/v2handler"
	"github.com/jincaiw/GoDDI/internal/configdraft"
)

// The ETag returned by the draft endpoint must be usable directly as
// X-Draft-If-Match on the next edit. The v2 contract quotes the token, so an
// unquoted value would be rejected by a client that echoes it back.
func TestDraftETagRoundTripsIntoTheCASHeader(t *testing.T) {
	db := newControlServices(t)
	ds := configdraft.New(db)
	v2handler.SetDraftService(ds)
	t.Cleanup(func() { v2handler.SetDraftService(nil) })

	rid := uuid.New().String()
	d, err := ds.Create("ipam_subnet", rid, 0,
		json.RawMessage(`{"name":"old","enabled":true}`), "alice")
	if err != nil {
		t.Fatal(err)
	}

	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/ipam/subnets/{id}": v2handler.PatchIPAMSubnet,
	})
	r := httptest.NewRequest(http.MethodPatch, "/api/v2/ipam/subnets/"+rid,
		bytes.NewBufferString(`{"name":"new"}`))
	r.Header.Set("X-Draft-Id", d.ID)
	r.Header.Set("X-Draft-If-Match", d.ETag()) // exactly what the client received
	r.Header.Set("Idempotency-Key", "idem-key-patch-subnet-001")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}

	updated, _ := ds.Get(d.ID)
	var content map[string]any
	if err := json.Unmarshal(updated.Content, &content); err != nil {
		t.Fatal(err)
	}
	if content["name"] != "new" || content["enabled"] != true {
		t.Fatalf("content = %v, want name changed and enabled preserved", content)
	}
}
