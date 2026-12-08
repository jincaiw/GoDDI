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

func newDraftWriteEnv(t *testing.T) {
	t.Helper()
	db := newControlServices(t)
	ds := configdraft.New(db)
	v2handler.SetDraftService(ds)
	t.Cleanup(func() { v2handler.SetDraftService(nil) })
}

func createDraftReq(t *testing.T, key string) *http.Request {
	t.Helper()
	body := `{"baseRevision":"7","label":"my draft"}`
	r := httptest.NewRequest(http.MethodPost,
		"/api/v2/config/drafts?resourceType=dns_zone&resourceId=zone-1",
		bytes.NewBufferString(body))
	if key != "" {
		r.Header.Set("Idempotency-Key", key)
	}
	return r
}

// The same key with the same input returns the same draft, not a second one.
func TestCreateDraftIsIdempotent(t *testing.T) {
	newDraftWriteEnv(t)
	key := "idem-key-create-draft-001"

	rec1 := httptest.NewRecorder()
	v2handler.CreateDraft(rec1, createDraftReq(t, key))
	if rec1.Code != http.StatusCreated {
		t.Fatalf("first status = %d, body = %s", rec1.Code, rec1.Body.String())
	}
	if rec1.Header().Get("X-Draft-ETag") == "" {
		t.Fatal("no X-Draft-ETag on the create response")
	}
	if rec1.Header().Get("Location") == "" {
		t.Fatal("no Location on the create response")
	}
	var first v2handler.Draft
	if err := json.Unmarshal(rec1.Body.Bytes(), &first); err != nil {
		t.Fatal(err)
	}

	dumpResponse(t, "postConfigDrafts", rec1.Body.Bytes())

	rec2 := httptest.NewRecorder()
	v2handler.CreateDraft(rec2, createDraftReq(t, key))
	if rec2.Code != http.StatusCreated {
		t.Fatalf("replay status = %d", rec2.Code)
	}
	if rec2.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatal("a replay was not marked as such")
	}
	var second v2handler.Draft
	if err := json.Unmarshal(rec2.Body.Bytes(), &second); err != nil {
		t.Fatal(err)
	}
	if first.ID != second.ID || second.ID == "" {
		t.Fatalf("replay created a different draft: %s vs %s", first.ID, second.ID)
	}
}

// A mutation with no idempotency key is refused before it reaches the service.
func TestCreateDraftWithoutAnIdempotencyKeyIsRefused(t *testing.T) {
	newDraftWriteEnv(t)
	rec := httptest.NewRecorder()
	v2handler.CreateDraft(rec, createDraftReq(t, ""))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Fatalf("content type = %q", ct)
	}
}

// A malformed baseRevision or a missing resource scope is refused.
func TestCreateDraftRefusesInvalidInput(t *testing.T) {
	newDraftWriteEnv(t)
	for _, tc := range []struct {
		name, body, query string
	}{
		{"bad-base", `{"baseRevision":"-1","label":"x"}`, "resourceType=dns_zone&resourceId=zone-1"},
		{"no-label", `{"baseRevision":"0","label":""}`, "resourceType=dns_zone&resourceId=zone-1"},
		{"no-resource", `{"baseRevision":"0","label":"x"}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/api/v2/config/drafts?"+tc.query,
				bytes.NewBufferString(tc.body))
			r.Header.Set("Idempotency-Key", "idem-key-"+tc.name+"-001")
			rec := httptest.NewRecorder()
			v2handler.CreateDraft(rec, r)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", rec.Code)
			}
		})
	}
}
