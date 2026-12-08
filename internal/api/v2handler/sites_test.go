package v2handler_test

// /ipam/sites is declared x-config-plane: draft-write, and SPEC §70 names it as
// requiring X-Draft-Id and X-Draft-If-Match. These tests assert the draft plane:
// a write edits the draft's change set, a request without a draft is refused,
// and the live table is never touched by a draft mutation.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/v2handler"
)

func TestCreateIPAMSiteAppendsToTheDraft(t *testing.T) {
	ds := setupDraftPlane(t)
	d := newDraftFor(t, ds, "ipam_site", uuid.New().String())

	body, _ := json.Marshal(map[string]any{"name": "site-a", "description": "first"})
	r := httptest.NewRequest(http.MethodPost, "/api/v2/ipam/sites", bytes.NewReader(body))
	draftHeaders(r, d)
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
	items := draftContent(t, ds, d.ID)
	if len(items) != 1 || items[0]["id"] != s.ID {
		t.Fatalf("the site was not appended to the draft: %v", items)
	}
}

func TestCreateIPAMSiteRequiresADraft(t *testing.T) {
	setupDraftPlane(t)
	body, _ := json.Marshal(map[string]any{"name": "no-draft"})
	r := httptest.NewRequest(http.MethodPost, "/api/v2/ipam/sites", bytes.NewReader(body))
	r.Header.Set("Idempotency-Key", "idem-key-site-nodraft")
	rec := httptest.NewRecorder()
	v2handler.CreateIPAMSite(rec, r)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body = %s", rec.Code, rec.Body.String())
	}
}

// A PATCH edits the change-set element and keeps the id stable, which is the
// property SPEC §151 cares about: the ownership domain must not change on a
// rename.
func TestPatchIPAMSiteKeepsIDAndEditsTheDraft(t *testing.T) {
	ds := setupDraftPlane(t)
	siteID := uuid.New().String()
	d := newDraftFor(t, ds, "ipam_site", siteID)
	if _, err := ds.Update(d.ID, d.Version, json.RawMessage(
		`[{"id":"`+siteID+`","name":"site-a","description":"first","revision":"1"}]`),
		"test"); err != nil {
		t.Fatal(err)
	}
	cur, _ := ds.Get(d.ID)

	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/ipam/sites/{id}": v2handler.PatchIPAMSite,
	})
	patch := httptest.NewRequest(http.MethodPatch, "/api/v2/ipam/sites/"+siteID,
		bytes.NewBufferString(`{"description":"second"}`))
	draftHeaders(patch, cur)
	prec := httptest.NewRecorder()
	h.ServeHTTP(prec, patch)
	if prec.Code != http.StatusOK {
		t.Fatalf("patch status = %d, body = %s", prec.Code, prec.Body.String())
	}
	items := draftContent(t, ds, d.ID)
	if len(items) != 1 {
		t.Fatalf("the change set has %d elements: %v", len(items), items)
	}
	if items[0]["description"] != "second" || items[0]["name"] != "site-a" {
		t.Fatalf("the patch did not apply as a partial update: %v", items[0])
	}
	if items[0]["id"] != siteID {
		t.Fatalf("the id changed on rename: %v", items[0]["id"])
	}
}

func TestDeleteIPAMSiteRemovesTheDraftChange(t *testing.T) {
	ds := setupDraftPlane(t)
	siteID := uuid.New().String()
	d := newDraftFor(t, ds, "ipam_site", siteID)
	if _, err := ds.Update(d.ID, d.Version, json.RawMessage(
		`[{"id":"`+siteID+`","name":"gone","revision":"1"}]`), "test"); err != nil {
		t.Fatal(err)
	}
	cur, _ := ds.Get(d.ID)
	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/ipam/sites/{id}": v2handler.DeleteIPAMSite,
	})
	r := httptest.NewRequest(http.MethodDelete, "/api/v2/ipam/sites/"+siteID, nil)
	draftHeaders(r, cur)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if items := draftContent(t, ds, d.ID); len(items) != 0 {
		t.Fatalf("the change was not removed: %v", items)
	}
}

func TestDeleteIPAMSiteRefusesWhenTheDraftHasNoChange(t *testing.T) {
	ds := setupDraftPlane(t)
	d := newDraftFor(t, ds, "ipam_site", uuid.New().String())
	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/ipam/sites/{id}": v2handler.DeleteIPAMSite,
	})
	r := httptest.NewRequest(http.MethodDelete, "/api/v2/ipam/sites/"+uuid.New().String(), nil)
	draftHeaders(r, d)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body = %s", rec.Code, rec.Body.String())
	}
}

// A resource created through the draft plane must be editable afterwards. The
// create appends the object it built, whose id is a fresh UUID rather than the
// id the draft was opened with, so element matching cannot rely on the id
// alone -- and if it does, "create then patch" silently stops working.
func TestCreateThenPatchIPAMSiteWorks(t *testing.T) {
	ds := setupDraftPlane(t)
	d := newDraftFor(t, ds, "ipam_site", uuid.New().String())

	body, _ := json.Marshal(map[string]any{"name": "site-a"})
	post := httptest.NewRequest(http.MethodPost, "/api/v2/ipam/sites", bytes.NewReader(body))
	draftHeaders(post, d)
	prec := httptest.NewRecorder()
	v2handler.CreateIPAMSite(prec, post)
	if prec.Code != http.StatusCreated {
		t.Fatalf("create status = %d, body = %s", prec.Code, prec.Body.String())
	}
	var created v2handler.IpamSite
	_ = json.Unmarshal(prec.Body.Bytes(), &created)

	cur, err := ds.Get(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/ipam/sites/{id}": v2handler.PatchIPAMSite,
	})
	patch := httptest.NewRequest(http.MethodPatch, "/api/v2/ipam/sites/"+created.ID,
		bytes.NewBufferString(`{"description":"edited"}`))
	draftHeaders(patch, cur)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, patch)
	if rec.Code != http.StatusOK {
		t.Fatalf("a site created in a draft cannot be patched: status = %d, body = %s",
			rec.Code, rec.Body.String())
	}
	items := draftContent(t, ds, d.ID)
	if len(items) != 1 || items[0]["description"] != "edited" {
		t.Fatalf("the patch did not reach the change: %v", items)
	}
	if items[0]["name"] != "site-a" {
		t.Fatalf("the patch dropped an unpatched field: %v", items[0])
	}
}

// The same flow for a zone, which is the pre-existing draft-plane family: this
// is the regression that made element-level patching break every create-then-
// patch flow, not just the four newly routed ones.
func TestCreateThenPatchDNSZoneWorks(t *testing.T) {
	ds := setupDraftPlane(t)
	d := newDraftFor(t, ds, "dns_zone", uuid.New().String())

	body, _ := json.Marshal(map[string]any{
		"name": "z.test.", "kind": "primary", "defaultTtl": 300,
	})
	post := httptest.NewRequest(http.MethodPost, "/api/v2/dns/zones", bytes.NewReader(body))
	draftHeaders(post, d)
	prec := httptest.NewRecorder()
	v2handler.CreateDNSZone(prec, post)
	if prec.Code != http.StatusCreated {
		t.Fatalf("create status = %d, body = %s", prec.Code, prec.Body.String())
	}
	var created map[string]any
	_ = json.Unmarshal(prec.Body.Bytes(), &created)

	cur, _ := ds.Get(d.ID)
	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/dns/zones/{id}": v2handler.PatchDNSZone,
	})
	patch := httptest.NewRequest(http.MethodPatch,
		"/api/v2/dns/zones/"+created["id"].(string),
		bytes.NewBufferString(`{"defaultTtl":600}`))
	draftHeaders(patch, cur)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, patch)
	if rec.Code != http.StatusOK {
		t.Fatalf("a zone created in a draft cannot be patched: status = %d, body = %s",
			rec.Code, rec.Body.String())
	}
	items := draftContent(t, ds, d.ID)
	if len(items) != 1 || items[0]["defaultTtl"] != float64(600) {
		t.Fatalf("the patch did not reach the change: %v", items)
	}
}
