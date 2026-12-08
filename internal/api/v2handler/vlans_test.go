package v2handler_test

// /ipam/vlans is declared x-config-plane: draft-write and named in SPEC §70.
// The draft-plane behaviour is asserted here, plus SPEC §151's VLAN boundary:
// 0 and 4095 are not business VLANs and are refused at write.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/v2handler"
)

func TestCreateIPAMVlanRefusesReservedNumbers(t *testing.T) {
	ds := setupDraftPlane(t)
	site, space := uuid.New().String(), uuid.New().String()
	post := func(number int) (int, []byte) {
		d := newDraftFor(t, ds, "ipam_vlan", uuid.New().String())
		body, _ := json.Marshal(map[string]any{
			"siteId": site, "spaceId": space, "number": number, "name": "vlan",
		})
		r := httptest.NewRequest(http.MethodPost, "/api/v2/ipam/vlans", bytes.NewReader(body))
		draftHeaders(r, d)
		rec := httptest.NewRecorder()
		v2handler.CreateIPAMVlan(rec, r)
		if rec.Code == http.StatusCreated {
			// A refused number must leave the draft empty.
			if items := draftContent(t, ds, d.ID); len(items) != 0 {
				t.Fatalf("VLAN %d wrote %d change(s) to the draft", number, len(items))
			}
		}
		return rec.Code, rec.Body.Bytes()
	}
	// SPEC §151: 0 and 4095 are not business VLANs.
	if status, body := post(0); status != http.StatusBadRequest {
		t.Fatalf("VLAN 0: status = %d, want 400; body = %s", status, body)
	}
	if status, body := post(4095); status != http.StatusBadRequest {
		t.Fatalf("VLAN 4095: status = %d, want 400; body = %s", status, body)
	}
}

func TestCreateIPAMVlanAppendsToTheDraft(t *testing.T) {
	ds := setupDraftPlane(t)
	site, space := uuid.New().String(), uuid.New().String()
	d := newDraftFor(t, ds, "ipam_vlan", uuid.New().String())
	body, _ := json.Marshal(map[string]any{
		"siteId": site, "spaceId": space, "number": 100, "name": "vlan-100",
	})
	r := httptest.NewRequest(http.MethodPost, "/api/v2/ipam/vlans", bytes.NewReader(body))
	draftHeaders(r, d)
	rec := httptest.NewRecorder()
	v2handler.CreateIPAMVlan(rec, r)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var v v2handler.IpamVlan
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if v.Number != 100 || v.SiteID != site || v.SpaceID != space || v.ID == "" {
		t.Fatalf("vlan = %+v", v)
	}
	items := draftContent(t, ds, d.ID)
	if len(items) != 1 || items[0]["id"] != v.ID {
		t.Fatalf("the VLAN was not appended to the draft: %v", items)
	}
	if items[0]["number"] != float64(100) {
		t.Fatalf("the draft lost the VLAN number: %v", items[0])
	}
}

func TestCreateIPAMVlanRequiresADraft(t *testing.T) {
	setupDraftPlane(t)
	body, _ := json.Marshal(map[string]any{
		"siteId": uuid.New().String(), "spaceId": uuid.New().String(),
		"number": 100, "name": "vlan",
	})
	r := httptest.NewRequest(http.MethodPost, "/api/v2/ipam/vlans", bytes.NewReader(body))
	r.Header.Set("Idempotency-Key", "idem-key-vlan-nodraft")
	rec := httptest.NewRecorder()
	v2handler.CreateIPAMVlan(rec, r)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body = %s", rec.Code, rec.Body.String())
	}
}

func TestPatchIPAMVlanKeepsID(t *testing.T) {
	ds := setupDraftPlane(t)
	site, space := uuid.New().String(), uuid.New().String()
	vlanID := uuid.New().String()
	d := newDraftFor(t, ds, "ipam_vlan", vlanID)
	if _, err := ds.Update(d.ID, d.Version, json.RawMessage(fmt.Sprintf(
		`[{"id":%q,"siteId":%q,"spaceId":%q,"number":200,"name":"before","revision":"1"}]`,
		vlanID, site, space)), "test"); err != nil {
		t.Fatal(err)
	}
	cur, _ := ds.Get(d.ID)

	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/ipam/vlans/{id}": v2handler.PatchIPAMVlan,
	})
	patch := httptest.NewRequest(http.MethodPatch, "/api/v2/ipam/vlans/"+vlanID,
		bytes.NewBufferString(`{"name":"after"}`))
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
	if items[0]["id"] != vlanID || items[0]["number"] != float64(200) {
		t.Fatalf("the patch changed the id or number: %v", items[0])
	}
	if items[0]["name"] != "after" {
		t.Fatalf("the patch did not apply: %v", items[0])
	}
}
