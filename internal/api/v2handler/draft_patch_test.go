package v2handler_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jincaiw/GoDDI/internal/api/v2handler"
	"github.com/jincaiw/GoDDI/internal/configdraft"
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
