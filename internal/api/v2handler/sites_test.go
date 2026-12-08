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

func TestCreateIPAMSiteThenPatchAndDelete(t *testing.T) {
	db := newControlServices(t)
	prev := handler.IPAMServices
	handler.IPAMServices = &handler.IPAMServiceContainer{DB: db}
	t.Cleanup(func() { handler.IPAMServices = prev })

	body, _ := json.Marshal(map[string]any{"name": "site-a", "description": "first"})
	r := httptest.NewRequest(http.MethodPost, "/api/v2/ipam/sites", bytes.NewReader(body))
	r.Header.Set("Idempotency-Key", "idem-key-site-001")
	rec := httptest.NewRecorder()
	v2handler.CreateIPAMSite(rec, r)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var s v2handler.IpamSite
	if err := json.Unmarshal(rec.Body.Bytes(), &s); err != nil {
		t.Fatal(err)
	}
	if s.ID == "" || s.Revision != "1" || s.Description != "first" {
		t.Fatalf("site = %+v", s)
	}

	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/ipam/sites/{id}": v2handler.PatchIPAMSite,
	})
	patch := httptest.NewRequest(http.MethodPatch, "/api/v2/ipam/sites/"+s.ID,
		bytes.NewBufferString(`{"description":"second"}`))
	prec := httptest.NewRecorder()
	h.ServeHTTP(prec, patch)
	if prec.Code != http.StatusOK {
		t.Fatalf("patch status = %d, body = %s", prec.Code, prec.Body.String())
	}
	var patched v2handler.IpamSite
	_ = json.Unmarshal(prec.Body.Bytes(), &patched)
	if patched.Name != "site-a" || patched.Description != "second" || patched.Revision != "2" {
		t.Fatalf("patched = %+v", patched)
	}
	if patched.ID != s.ID {
		t.Fatalf("id changed on rename: %s -> %s", s.ID, patched.ID)
	}
}

func TestDeleteIPAMSiteRefusesUnknown(t *testing.T) {
	db := newControlServices(t)
	prev := handler.IPAMServices
	handler.IPAMServices = &handler.IPAMServiceContainer{DB: db}
	t.Cleanup(func() { handler.IPAMServices = prev })
	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/ipam/sites/{id}": v2handler.DeleteIPAMSite,
	})
	r := httptest.NewRequest(http.MethodDelete, "/api/v2/ipam/sites/"+uuid.New().String(), nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}
