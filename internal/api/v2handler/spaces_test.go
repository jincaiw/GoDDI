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

func ipamSpaceEnv(t *testing.T) func() {
	t.Helper()
	db := newControlServices(t)
	prev := handler.IPAMServices
	handler.IPAMServices = &handler.IPAMServiceContainer{DB: db}
	return func() { handler.IPAMServices = prev }
}

func TestCreateIPAMSpaceKeepsIDIndependentOfSiteAndVRF(t *testing.T) {
	defer ipamSpaceEnv(t)()
	site, site2 := uuid.New().String(), uuid.New().String()
	body, _ := json.Marshal(map[string]any{
		"siteId": site, "name": "space-a", "vrf": "vrf-10",
		"siteIds": []string{site, site2},
	})
	r := httptest.NewRequest(http.MethodPost, "/api/v2/ipam/spaces", bytes.NewReader(body))
	r.Header.Set("Idempotency-Key", "idem-key-space-001")
	rec := httptest.NewRecorder()
	v2handler.CreateIPAMSpace(rec, r)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var s v2handler.IpamSpace
	if err := json.Unmarshal(rec.Body.Bytes(), &s); err != nil {
		t.Fatal(err)
	}
	// SPEC §151: the ownership domain must not be derived from a site name or
	// a VRF display name. The id is an independent UUID.
	if s.ID == site || s.ID == site2 || s.ID == "" {
		t.Fatalf("id = %q was derived from a site id", s.ID)
	}
	if s.SiteID != site || s.VRF != "vrf-10" || s.Revision != "1" {
		t.Fatalf("space = %+v", s)
	}
	if len(s.SiteIDs) != 2 {
		t.Fatalf("siteIds = %v", s.SiteIDs)
	}
}

func TestCreateIPAMSpaceRefusesSiteSetWithoutPrimary(t *testing.T) {
	defer ipamSpaceEnv(t)()
	primary, other := uuid.New().String(), uuid.New().String()
	body, _ := json.Marshal(map[string]any{
		"siteId": primary, "name": "bad", "vrf": "v",
		"siteIds": []string{other},
	})
	r := httptest.NewRequest(http.MethodPost, "/api/v2/ipam/spaces", bytes.NewReader(body))
	r.Header.Set("Idempotency-Key", "idem-key-space-002")
	rec := httptest.NewRecorder()
	v2handler.CreateIPAMSpace(rec, r)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body = %s", rec.Code, rec.Body.String())
	}
}

func TestPatchIPAMSpaceDoesNotChangeID(t *testing.T) {
	defer ipamSpaceEnv(t)()
	site := uuid.New().String()
	body, _ := json.Marshal(map[string]any{"siteId": site, "name": "before", "vrf": "old"})
	r := httptest.NewRequest(http.MethodPost, "/api/v2/ipam/spaces", bytes.NewReader(body))
	r.Header.Set("Idempotency-Key", "idem-key-space-003")
	rec := httptest.NewRecorder()
	v2handler.CreateIPAMSpace(rec, r)
	var created v2handler.IpamSpace
	_ = json.Unmarshal(rec.Body.Bytes(), &created)

	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/ipam/spaces/{id}": v2handler.PatchIPAMSpace,
	})
	patch := httptest.NewRequest(http.MethodPatch, "/api/v2/ipam/spaces/"+created.ID,
		bytes.NewBufferString(`{"name":"after","vrf":"new"}`))
	prec := httptest.NewRecorder()
	h.ServeHTTP(prec, patch)
	if prec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", prec.Code, prec.Body.String())
	}
	var patched v2handler.IpamSpace
	_ = json.Unmarshal(prec.Body.Bytes(), &patched)
	if patched.ID != created.ID {
		t.Fatalf("id changed on rename: %s -> %s", created.ID, patched.ID)
	}
	if patched.Name != "after" || patched.VRF != "new" || patched.Revision != "2" {
		t.Fatalf("space = %+v", patched)
	}
}
