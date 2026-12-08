package v2handler_test

// /ipam/spaces is declared x-config-plane: draft-write and named in SPEC §70.
// The draft-plane behaviour is asserted here; the properties SPEC §151 cares
// about (an id that is not derived from a site or VRF, and a siteIds set that
// includes the primary site) are asserted on the change the draft receives.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/v2handler"
)

func TestCreateIPAMSpaceKeepsIDIndependentOfSiteAndVRF(t *testing.T) {
	ds := setupDraftPlane(t)
	d := newDraftFor(t, ds, "ipam_space", uuid.New().String())
	site, site2 := uuid.New().String(), uuid.New().String()
	body, _ := json.Marshal(map[string]any{
		"siteId": site, "name": "space-a", "vrf": "vrf-10",
		"siteIds": []string{site, site2},
	})
	r := httptest.NewRequest(http.MethodPost, "/api/v2/ipam/spaces", bytes.NewReader(body))
	draftHeaders(r, d)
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
	items := draftContent(t, ds, d.ID)
	if len(items) != 1 || items[0]["id"] != s.ID {
		t.Fatalf("the space was not appended to the draft: %v", items)
	}
}

func TestCreateIPAMSpaceRequiresADraft(t *testing.T) {
	setupDraftPlane(t)
	body, _ := json.Marshal(map[string]any{
		"siteId": uuid.New().String(), "name": "no-draft", "vrf": "v",
	})
	r := httptest.NewRequest(http.MethodPost, "/api/v2/ipam/spaces", bytes.NewReader(body))
	r.Header.Set("Idempotency-Key", "idem-key-space-nodraft")
	rec := httptest.NewRecorder()
	v2handler.CreateIPAMSpace(rec, r)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body = %s", rec.Code, rec.Body.String())
	}
}

// A siteIds set that omits the primary siteId is refused: the contract calls it
// "including primary siteId", and accepting it would store a space whose
// declared site set does not contain itself.
func TestCreateIPAMSpaceRefusesSiteSetWithoutPrimary(t *testing.T) {
	ds := setupDraftPlane(t)
	d := newDraftFor(t, ds, "ipam_space", uuid.New().String())
	primary, other := uuid.New().String(), uuid.New().String()
	body, _ := json.Marshal(map[string]any{
		"siteId": primary, "name": "bad", "vrf": "v",
		"siteIds": []string{other},
	})
	r := httptest.NewRequest(http.MethodPost, "/api/v2/ipam/spaces", bytes.NewReader(body))
	draftHeaders(r, d)
	rec := httptest.NewRecorder()
	v2handler.CreateIPAMSpace(rec, r)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body = %s", rec.Code, rec.Body.String())
	}
	if items := draftContent(t, ds, d.ID); len(items) != 0 {
		t.Fatalf("a refused create wrote %d change(s)", len(items))
	}
}

func TestPatchIPAMSpaceDoesNotChangeID(t *testing.T) {
	ds := setupDraftPlane(t)
	spaceID, site := uuid.New().String(), uuid.New().String()
	d := newDraftFor(t, ds, "ipam_space", spaceID)
	if _, err := ds.Update(d.ID, d.Version, json.RawMessage(
		`[{"id":"`+spaceID+`","siteId":"`+site+`","name":"before","vrf":"old",`+
			`"revision":"1","siteIds":["`+site+`"]}]`), "test"); err != nil {
		t.Fatal(err)
	}
	cur, _ := ds.Get(d.ID)

	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/ipam/spaces/{id}": v2handler.PatchIPAMSpace,
	})
	patch := httptest.NewRequest(http.MethodPatch, "/api/v2/ipam/spaces/"+spaceID,
		bytes.NewBufferString(`{"name":"after","vrf":"new"}`))
	draftHeaders(patch, cur)
	prec := httptest.NewRecorder()
	h.ServeHTTP(prec, patch)
	if prec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", prec.Code, prec.Body.String())
	}
	items := draftContent(t, ds, d.ID)
	if len(items) != 1 {
		t.Fatalf("the change set has %d elements: %v", len(items), items)
	}
	if items[0]["id"] != spaceID {
		t.Fatalf("id changed on rename: %v", items[0]["id"])
	}
	if items[0]["name"] != "after" || items[0]["vrf"] != "new" {
		t.Fatalf("the patch did not apply: %v", items[0])
	}
	if items[0]["siteId"] != site {
		t.Fatalf("the patch dropped an unpatched field: %v", items[0])
	}
}
