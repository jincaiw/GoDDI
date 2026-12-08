package v2handler_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/v2handler"
	"github.com/jincaiw/GoDDI/internal/configdraft"
)

// A key reused with the same body replays the first result. A key reused with
// a different body is a conflict: returning the old result would tell the
// client its new command succeeded when it did not run at all.
func TestCreateDraftIdempotencyConflict(t *testing.T) {
	db := newControlServices(t)
	ds := configdraft.New(db)
	v2handler.SetDraftService(ds)
	t.Cleanup(func() { v2handler.SetDraftService(nil) })

	// The contract's digest covers the canonical query too, so a real replay
	// must use the same URL as well as the same body and key.
	resourceID := uuid.New().String()
	call := func(label, key string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]string{
			"baseRevision": "0", "label": label,
		})
		r := httptest.NewRequest(http.MethodPost, "/api/v2/config/drafts?resourceType=dns_zone&resourceId="+resourceID,
			bytes.NewReader(body))
		r.Header.Set("Idempotency-Key", key)
		rec := httptest.NewRecorder()
		v2handler.CreateDraft(rec, r)
		return rec
	}

	first := call("first", "idem-key-conflict-001")
	if first.Code != http.StatusCreated {
		t.Fatalf("first status = %d, body = %s", first.Code, first.Body.String())
	}
	// Same key, same body: replay with the first result.
	replay := call("first", "idem-key-conflict-001")
	if replay.Code != http.StatusCreated {
		t.Fatalf("replay status = %d", replay.Code)
	}
	if replay.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatal("an identical replay was not marked as replayed")
	}

	// Same key, different body: 409 IDEMPOTENCY_CONFLICT, and no new draft.
	conflict := call("different", "idem-key-conflict-001")
	if conflict.Code != http.StatusConflict {
		t.Fatalf("conflict status = %d, want 409; body = %s", conflict.Code, conflict.Body.String())
	}
	dumpProblem(t, "postConfigDrafts-409", conflict)
	var problem struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(conflict.Body.Bytes(), &problem); err != nil {
		t.Fatal(err)
	}
	if problem.Code != "IDEMPOTENCY_CONFLICT" {
		t.Fatalf("code = %q", problem.Code)
	}
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM config_drafts`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("drafts = %d, want 1 (the conflict must not create a draft)", count)
	}
}
