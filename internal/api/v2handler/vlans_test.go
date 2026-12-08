package v2handler_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/api/v2handler"
)

func vlanEnv(t *testing.T) func() {
	t.Helper()
	db := newControlServices(t)
	prev := handler.IPAMServices
	handler.IPAMServices = &handler.IPAMServiceContainer{DB: db}
	return func() { handler.IPAMServices = prev }
}

func TestCreateIPAMVlanAndRefuseReservedNumbers(t *testing.T) {
	defer vlanEnv(t)()
	site, space := uuid.New().String(), uuid.New().String()
	post := func(number int) (int, []byte) {
		body, _ := json.Marshal(map[string]any{
			"siteId": site, "spaceId": space, "number": number, "name": "vlan",
		})
		r := httptest.NewRequest(http.MethodPost, "/api/v2/ipam/vlans", bytes.NewReader(body))
		r.Header.Set("Idempotency-Key", fmt.Sprintf("idem-key-vlan-number-%d-001", number))
		rec := httptest.NewRecorder()
		v2handler.CreateIPAMVlan(rec, r)
		return rec.Code, rec.Body.Bytes()
	}
	// SPEC §151: 0 and 4095 are not business VLANs.
	if status, body := post(0); status != http.StatusBadRequest {
		t.Fatalf("VLAN 0: status = %d, want 400; body = %s", status, body)
	}
	if status, body := post(4095); status != http.StatusBadRequest {
		t.Fatalf("VLAN 4095: status = %d, want 400; body = %s", status, body)
	}
	status, body := post(100)
	if status != http.StatusCreated {
		t.Fatalf("VLAN 100: status = %d, body = %s", status, body)
	}
	var v v2handler.IpamVlan
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatal(err)
	}
	if v.Number != 100 || v.SiteID != site || v.SpaceID != space || v.ID == "" {
		t.Fatalf("vlan = %+v", v)
	}
}

func TestPatchIPAMVlanKeepsID(t *testing.T) {
	defer vlanEnv(t)()
	site, space := uuid.New().String(), uuid.New().String()
	body, _ := json.Marshal(map[string]any{
		"siteId": site, "spaceId": space, "number": 200, "name": "before",
	})
	r := httptest.NewRequest(http.MethodPost, "/api/v2/ipam/vlans", bytes.NewReader(body))
	r.Header.Set("Idempotency-Key", "idem-key-vlan-patch")
	rec := httptest.NewRecorder()
	v2handler.CreateIPAMVlan(rec, r)
	var created v2handler.IpamVlan
	_ = json.Unmarshal(rec.Body.Bytes(), &created)

	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/ipam/vlans/{id}": v2handler.PatchIPAMVlan,
	})
	patch := httptest.NewRequest(http.MethodPatch, "/api/v2/ipam/vlans/"+created.ID,
		bytes.NewBufferString(`{"name":"after"}`))
	prec := httptest.NewRecorder()
	h.ServeHTTP(prec, patch)
	if prec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", prec.Code, prec.Body.String())
	}
	var patched v2handler.IpamVlan
	_ = json.Unmarshal(prec.Body.Bytes(), &patched)
	if patched.ID != created.ID || patched.Number != 200 || patched.Name != "after" || patched.Revision != "2" {
		t.Fatalf("patched = %+v", patched)
	}
}
