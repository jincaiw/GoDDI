package v2handler_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jincaiw/GoDDI/internal/api/v2handler"
	"github.com/jincaiw/GoDDI/internal/configdraft"
	"github.com/jincaiw/GoDDI/internal/rbac"
)

const (
	patchDraftID  = "11111111-2222-3333-4444-555555555555"
	patchZoneID   = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	patchDraftKey = "idem-key-patch-draft-001"
)

func newPatchDraft(t *testing.T) *configdraft.Service {
	t.Helper()
	db := newControlServices(t)
	ds := configdraft.New(db)
	v2handler.SetDraftService(ds)
	t.Cleanup(func() { v2handler.SetDraftService(nil) })
	// Create a draft with a known id and content.
	if _, err := db.Exec(`
		INSERT INTO config_drafts (draft_id, resource_type, resource_id, base_revision,
			version, content, content_hash, actor)
		VALUES (?, 'dns_zone', ?, 1, 1, ?, ?, 'alice')`,
		patchDraftID, patchZoneID,
		`{"name":"old.example.","defaultTtl":300}`, "hash"); err != nil {
		t.Fatal(err)
	}
	return ds
}

func patchReq(t *testing.T, id, etag, key, body string) *http.Request {
	t.Helper()
	r := httptest.NewRequest(http.MethodPatch,
		"/api/v2/dns/zones/"+patchZoneID, bytes.NewBufferString(body))
	if id != "" {
		r.Header.Set("X-Draft-Id", id)
	}
	if etag != "" {
		r.Header.Set("X-Draft-If-Match", etag)
	}
	if key != "" {
		r.Header.Set("Idempotency-Key", key)
	}
	return r
}

// A valid CAS edit applies the merge patch and returns the new ETag.
func TestPatchDraftAppliesMergePatch(t *testing.T) {
	ds := newPatchDraft(t)
	etag := `"d:` + patchDraftID + `:1"`
	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/dns/zones/{id}": v2handler.PatchDNSZone,
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, patchReq(t, patchDraftID, etag, patchDraftKey, `{"name":"new.example."}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	newETag := rec.Header().Get("X-Draft-ETag")
	if newETag == "" || newETag == etag {
		t.Fatalf("ETag = %q, want a new version", newETag)
	}
	d, err := ds.Get(patchDraftID)
	if err != nil {
		t.Fatal(err)
	}
	if d.Version != 2 {
		t.Fatalf("version = %d, want 2", d.Version)
	}
	var content map[string]any
	if err := json.Unmarshal(d.Content, &content); err != nil {
		t.Fatal(err)
	}
	if content["name"] != "new.example." {
		t.Fatalf("name = %v", content["name"])
	}
	if content["defaultTtl"] != float64(300) {
		t.Fatalf("an omitted field changed: %v", content)
	}
}

// A stale ETag is a failed precondition, not a silent rebase.
func TestPatchDraftRefusesStaleVersion(t *testing.T) {
	ds := newPatchDraft(t)
	stale := `"d:` + patchDraftID + `:99"`
	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/dns/zones/{id}": v2handler.PatchDNSZone,
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, patchReq(t, patchDraftID, stale, "idem-key-stale-001", `{"name":"x"}`))
	if rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("status = %d, want 412", rec.Code)
	}
	d, _ := ds.Get(patchDraftID)
	if d.Version != 1 {
		t.Fatalf("a refused edit changed the draft to version %d", d.Version)
	}
}

// null removes an optional field per the contract's merge-patch semantics.
func TestPatchDraftNullRemovesAField(t *testing.T) {
	ds := newPatchDraft(t)
	etag := `"d:` + patchDraftID + `:1"`
	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/dns/zones/{id}": v2handler.PatchDNSZone,
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, patchReq(t, patchDraftID, etag,
		"idem-key-null-001", `{"defaultTtl":null}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	d, _ := ds.Get(patchDraftID)
	var content map[string]any
	if err := json.Unmarshal(d.Content, &content); err != nil {
		t.Fatal(err)
	}
	if _, ok := content["defaultTtl"]; ok {
		t.Fatalf("null did not remove the field: %v", content)
	}
	if content["name"] != "old.example." {
		t.Fatalf("an unrelated field changed: %v", content)
	}
}

// A draft's content is a change set: a resource POST appends an element and a
// PATCH edits one. Applying the merge patch to the array itself replaced the
// whole change set with the patched object, which silently discarded every
// other change in the draft and left content whose shape CreateInDraft and
// configver's normaliseContent refuse. This test pins the element-level edit.
func TestPatchDraftEditsTheChangeSetElementNotTheArray(t *testing.T) {
	ds := newPatchDraft(t)
	db := ds.DB()
	// Two changes in one draft: the named zone and an unrelated one.
	if _, err := db.Exec(`UPDATE config_drafts SET content = ?, version = 1
		WHERE draft_id = ?`,
		`[{"id":"`+patchZoneID+`","name":"a.test.","defaultTtl":300},`+
			`{"id":"99999999-9999-9999-9999-999999999999","name":"b.test.","defaultTtl":60}]`,
		patchDraftID); err != nil {
		t.Fatal(err)
	}

	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/dns/zones/{id}": v2handler.PatchDNSZone,
	})
	r := patchReq(t, patchDraftID, `"d:`+patchDraftID+`:1"`, patchDraftKey, `{"defaultTtl":600}`)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}

	var content string
	if err := db.QueryRow(`SELECT content FROM config_drafts WHERE draft_id = ?`,
		patchDraftID).Scan(&content); err != nil {
		t.Fatal(err)
	}
	var items []map[string]any
	if err := json.Unmarshal([]byte(content), &items); err != nil {
		t.Fatalf("the draft is no longer a change set: %v (%s)", err, content)
	}
	if len(items) != 2 {
		t.Fatalf("the change set has %d elements, want the 2 it started with: %s",
			len(items), content)
	}
	if items[0]["defaultTtl"] != float64(600) {
		t.Fatalf("the named change was not patched: %v", items[0])
	}
	if items[0]["name"] != "a.test." {
		t.Fatalf("the patch dropped an unpatched field: %v", items[0])
	}
	// The unrelated change must survive untouched.
	if items[1]["defaultTtl"] != float64(60) || items[1]["name"] != "b.test." {
		t.Fatalf("the patch modified a change it did not name: %v", items[1])
	}
}

// A patch that names a resource the change set does not contain is refused
// rather than applied to whatever element happens to be there.
func TestPatchDraftRefusesWhenTheChangeSetHasNoSuchElement(t *testing.T) {
	ds := newPatchDraft(t)
	if _, err := ds.DB().Exec(`UPDATE config_drafts SET content = ?, version = 1
		WHERE draft_id = ?`,
		`[{"id":"99999999-9999-9999-9999-999999999999","name":"b.test."}]`,
		patchDraftID); err != nil {
		t.Fatal(err)
	}
	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/dns/zones/{id}": v2handler.PatchDNSZone,
	})
	r := patchReq(t, patchDraftID, `"d:`+patchDraftID+`:1"`, patchDraftKey, `{"defaultTtl":600}`)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body = %s", rec.Code, rec.Body.String())
	}
}

// Every PATCH operation declares the resource itself as its 200 response
// schema. Returning the Draft envelope here made the response fail its own
// contract, so the body must be the patched element and the draft version must
// travel only in X-Draft-ETag.
func TestPatchDraftReturnsTheResourceNotTheDraft(t *testing.T) {
	ds := newPatchDraft(t)
	if _, err := ds.Update(patchDraftID, 1, json.RawMessage(
		`[{"id":"`+patchZoneID+`","name":"a.test.","kind":"primary","defaultTtl":300,"revision":"1"}]`),
		"alice"); err != nil {
		t.Fatal(err)
	}
	cur, err := ds.Get(patchDraftID)
	if err != nil {
		t.Fatal(err)
	}

	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/dns/zones/{id}": v2handler.PatchDNSZone,
	})
	r := patchReq(t, patchDraftID, cur.ETag(), patchDraftKey, `{"defaultTtl":600}`)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	for _, draftOnly := range []string{"draftVersion", "contentHash", "validationId", "state"} {
		if _, present := body[draftOnly]; present {
			t.Fatalf("PATCH returned a Draft field %q, but the 200 schema is the resource: %s",
				draftOnly, rec.Body.String())
		}
	}
	if body["defaultTtl"] != float64(600) || body["name"] != "a.test." {
		t.Fatalf("PATCH did not return the patched resource: %s", rec.Body.String())
	}
	if etag := rec.Header().Get("X-Draft-ETag"); etag == "" {
		t.Fatal("PATCH did not return the next draft CAS token")
	}
	dumpResponse(t, "patchDnsZonesId", rec.Body.Bytes())
}

func TestDraftEditsRecheckParentAndChangedZone(t *testing.T) {
	ds := newPatchDraft(t)
	_, err := ds.DB().Exec(`INSERT INTO dns_zones(id,name,type,soa_mname,soa_rname,serial) VALUES('secret','secret.test.','primary','ns.','admin.',1);
 INSERT INTO dns_zone_permissions(id,zone_id,principal_type,principal_id,can_view,can_modify) VALUES('acl','secret','user','reviewer',1,0);
 UPDATE config_drafts SET content='[{"id":"aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee","name":"old.test."}]'`)
	if err != nil {
		t.Fatal(err)
	}
	h := chiRouter(map[string]http.HandlerFunc{"/api/v2/dns/zones/{id}": v2handler.PatchDNSZone})
	try := func(patch string, write bool) {
		t.Helper()
		req := patchReq(t, patchDraftID, `"d:`+patchDraftID+`:1"`, patchDraftKey, patch)
		a := &rbac.Access{}
		if write {
			a.Permissions = []rbac.Permission{{Resource: "dns", Action: "write"}}
		}
		req = req.WithContext(rbac.WithAccess(rbac.WithUserID(req.Context(), "reviewer"), a))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatal(rec.Code, rec.Body)
		}
	}
	try(`{"name":"other.test."}`, false)
	try(`{"zoneId":"secret"}`, true)
	if _, err = ds.DB().Exec("UPDATE config_drafts SET resource_id='secret'"); err != nil {
		t.Fatal(err)
	}
	try(`{"name":"other.test."}`, true)
	if d, err := ds.Get(patchDraftID); err != nil || d.Version != 1 {
		t.Fatal(d, err)
	}
}
