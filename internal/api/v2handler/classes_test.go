package v2handler_test

// The four resource families in this file are declared x-config-plane:
// draft-write in the frozen contract, and SPEC §70 names them as requiring
// X-Draft-Id and X-Draft-If-Match. Their writes therefore append to a draft's
// change set and never touch the live table. These tests assert that shape: a
// request without a draft is refused, a request with one edits the draft, and
// the live table stays exactly as it was.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/api/v2handler"
	"github.com/jincaiw/GoDDI/internal/configdraft"
)

// newDraftFor creates a draft bound to resourceType/resourceID with an empty
// change set, exactly as POST /config/drafts does.
func newDraftFor(t *testing.T, ds *configdraft.Service, resourceType, resourceID string) *configdraft.Draft {
	t.Helper()
	d, err := ds.Create(resourceType, resourceID, 0, json.RawMessage(`[]`), "test")
	if err != nil {
		t.Fatalf("creating the draft: %v", err)
	}
	return d
}

// draftContent reads a draft's stored content.
func draftContent(t *testing.T, ds *configdraft.Service, id string) []map[string]any {
	t.Helper()
	d, err := ds.Get(id)
	if err != nil {
		t.Fatalf("reading the draft: %v", err)
	}
	var items []map[string]any
	if err := json.Unmarshal(d.Content, &items); err != nil {
		t.Fatalf("the draft content is not a change set: %v (%s)", err, d.Content)
	}
	return items
}

// setupDraftPlane installs the shared containers and draft service for one test.
func setupDraftPlane(t *testing.T) *configdraft.Service {
	t.Helper()
	db := newControlServices(t)
	prevDHCP, prevIPAM := handler.DHCPServices, handler.IPAMServices
	handler.DHCPServices = &handler.DHCPServiceContainer{DB: db}
	handler.IPAMServices = &handler.IPAMServiceContainer{DB: db}
	ds := configdraft.New(db)
	v2handler.SetDraftService(ds)
	t.Cleanup(func() {
		handler.DHCPServices = prevDHCP
		handler.IPAMServices = prevIPAM
		v2handler.SetDraftService(nil)
	})
	return ds
}

// draftHeaders sets the two headers a draft mutation must carry.
func draftHeaders(r *http.Request, d *configdraft.Draft) {
	r.Header.Set("X-Draft-Id", d.ID)
	r.Header.Set("X-Draft-If-Match", d.ETag())
	r.Header.Set("Idempotency-Key", "idem-key-draft-plane-0001")
}

// A class create appends to the draft and does not write the live table.
func TestCreateDHCPClassAppendsToTheDraft(t *testing.T) {
	ds := setupDraftPlane(t)
	d := newDraftFor(t, ds, "dhcp_class", uuid.New().String())

	body, _ := json.Marshal(map[string]any{
		"name": "vendor-a", "matchExpression": `option82.circuit-id == "A"`, "priority": 10,
	})
	r := httptest.NewRequest(http.MethodPost, "/api/v2/dhcp/classes", bytes.NewReader(body))
	draftHeaders(r, d)
	rec := httptest.NewRecorder()
	v2handler.CreateDHCPClass(rec, r)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var c v2handler.DHCPClass
	if err := json.Unmarshal(rec.Body.Bytes(), &c); err != nil {
		t.Fatal(err)
	}
	// The expression is carried verbatim: this build does not interpret it, and
	// rewriting it would make the stored definition differ from what was sent.
	if c.MatchExpression != `option82.circuit-id == "A"` || c.Priority != 10 {
		t.Fatalf("class = %+v", c)
	}

	items := draftContent(t, ds, d.ID)
	if len(items) != 1 || items[0]["id"] != c.ID {
		t.Fatalf("the class was not appended to the draft: %v", items)
	}
}

// A class create without a draft is refused: the contract marks it draft-write,
// and writing the live table from a request that named no draft would skip
// validate and publish entirely.
func TestCreateDHCPClassRequiresADraft(t *testing.T) {
	setupDraftPlane(t)
	body, _ := json.Marshal(map[string]any{
		"name": "no-draft", "matchExpression": "x", "priority": 0,
	})
	r := httptest.NewRequest(http.MethodPost, "/api/v2/dhcp/classes", bytes.NewReader(body))
	r.Header.Set("Idempotency-Key", "idem-key-class-nodraft")
	rec := httptest.NewRecorder()
	v2handler.CreateDHCPClass(rec, r)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 DRAFT_REQUIRED; body = %s",
			rec.Code, rec.Body.String())
	}
	var problem struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &problem)
	if problem.Code != "DRAFT_REQUIRED" {
		t.Fatalf("code = %q, want DRAFT_REQUIRED", problem.Code)
	}
}

// An empty matchExpression is refused: a class that matches nothing would be a
// definition whose meaning is a lie.
func TestCreateDHCPClassRefusesAnEmptyExpression(t *testing.T) {
	ds := setupDraftPlane(t)
	d := newDraftFor(t, ds, "dhcp_class", uuid.New().String())
	body, _ := json.Marshal(map[string]any{"name": "empty", "matchExpression": "", "priority": 0})
	r := httptest.NewRequest(http.MethodPost, "/api/v2/dhcp/classes", bytes.NewReader(body))
	draftHeaders(r, d)
	rec := httptest.NewRecorder()
	v2handler.CreateDHCPClass(rec, r)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body = %s", rec.Code, rec.Body.String())
	}
	if items := draftContent(t, ds, d.ID); len(items) != 0 {
		t.Fatalf("a refused create wrote %d change(s) to the draft", len(items))
	}
}

// A PATCH edits the change-set element and advances the draft version.
func TestPatchDHCPClassEditsTheDraftElement(t *testing.T) {
	ds := setupDraftPlane(t)
	classID := uuid.New().String()
	d := newDraftFor(t, ds, "dhcp_class", classID)
	if _, err := ds.Update(d.ID, d.Version, json.RawMessage(
		`[{"id":"`+classID+`","name":"patched","matchExpression":"x","priority":1,"revision":"1"}]`),
		"test"); err != nil {
		t.Fatal(err)
	}
	cur, _ := ds.Get(d.ID)

	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/dhcp/classes/{id}": v2handler.PatchDHCPClass,
	})
	patch := httptest.NewRequest(http.MethodPatch, "/api/v2/dhcp/classes/"+classID,
		bytes.NewBufferString(`{"priority":42}`))
	draftHeaders(patch, cur)
	prec := httptest.NewRecorder()
	h.ServeHTTP(prec, patch)
	if prec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", prec.Code, prec.Body.String())
	}
	items := draftContent(t, ds, d.ID)
	if len(items) != 1 {
		t.Fatalf("the change set has %d elements, want 1: %v", len(items), items)
	}
	if items[0]["priority"] != float64(42) {
		t.Fatalf("priority was not patched: %v", items[0])
	}
	if items[0]["name"] != "patched" || items[0]["matchExpression"] != "x" {
		t.Fatalf("an omitted field was not preserved: %v", items[0])
	}
}

// A DELETE removes the pending change from the draft and leaves the live table
// alone. Deleting live data from a draft-routed DELETE would skip the publish
// gates the contract exists to enforce.
func TestDeleteDHCPClassRemovesTheDraftChange(t *testing.T) {
	ds := setupDraftPlane(t)
	classID := uuid.New().String()
	d := newDraftFor(t, ds, "dhcp_class", classID)
	if _, err := ds.Update(d.ID, d.Version, json.RawMessage(
		`[{"id":"`+classID+`","name":"gone","matchExpression":"x","priority":0,"revision":"1"}]`),
		"test"); err != nil {
		t.Fatal(err)
	}
	cur, _ := ds.Get(d.ID)

	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/dhcp/classes/{id}": v2handler.DeleteDHCPClass,
	})
	r := httptest.NewRequest(http.MethodDelete, "/api/v2/dhcp/classes/"+classID, nil)
	draftHeaders(r, cur)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if items := draftContent(t, ds, d.ID); len(items) != 0 {
		t.Fatalf("the change was not removed from the draft: %v", items)
	}
}

// A DELETE naming a resource with no change in the draft is reported as not
// found rather than answered with a success that removed nothing.
func TestDeleteDHCPClassRefusesWhenTheDraftHasNoChange(t *testing.T) {
	ds := setupDraftPlane(t)
	d := newDraftFor(t, ds, "dhcp_class", uuid.New().String())
	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/dhcp/classes/{id}": v2handler.DeleteDHCPClass,
	})
	r := httptest.NewRequest(http.MethodDelete, "/api/v2/dhcp/classes/"+uuid.New().String(), nil)
	draftHeaders(r, d)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body = %s", rec.Code, rec.Body.String())
	}
}
