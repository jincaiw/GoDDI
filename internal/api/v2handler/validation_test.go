package v2handler_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/jincaiw/GoDDI/internal/api/v2handler"
	"github.com/jincaiw/GoDDI/internal/configdraft"
)

func newValidateEnv(t *testing.T) (*configdraft.Service, string, string, int64) {
	t.Helper()
	db := newControlServices(t)
	ds := configdraft.New(db)
	v2handler.SetDraftService(ds)
	t.Cleanup(func() { v2handler.SetDraftService(nil) })

	d, err := ds.Create("dns_zone", "zone-1", 0, json.RawMessage(`{"name":"a.example."}`), "alice")
	if err != nil {
		t.Fatal(err)
	}
	return ds, d.ID, d.ContentHash, d.Version
}

func validateReq(id, version, hash, key string) *http.Request {
	body, _ := json.Marshal(map[string]string{
		"draftId": id, "draftVersion": version, "contentHash": hash,
	})
	r := httptest.NewRequest(http.MethodPost, "/api/v2/config/validate", bytes.NewReader(body))
	if key != "" {
		r.Header.Set("Idempotency-Key", key)
	}
	return r
}

// A validation for the current cut succeeds and carries the contract fields.
func TestValidateDraftAcceptsTheCurrentCut(t *testing.T) {
	_, id, hash, version := newValidateEnv(t)
	rec := httptest.NewRecorder()
	v2handler.ValidateDraft(rec, validateReq(id,
		formatInt(version), hash, "idem-key-validate-001"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"id", "draftId", "draftVersion", "baseRevision",
		"contentHash", "valid", "errors", "expiresAt"} {
		if _, ok := body[k]; !ok {
			t.Fatalf("validation is missing %q: %v", k, body)
		}
	}
	dumpResponse(t, "postConfigValidate", rec.Body.Bytes())
	if len(body) != 8 {
		t.Fatalf("validation has %d properties, want 8: %v", len(body), body)
	}
	if body["valid"] != true {
		t.Fatalf("valid = %v", body["valid"])
	}
	errs, _ := body["errors"].([]any)
	if errs == nil || len(errs) != 0 {
		t.Fatalf("errors = %v, want an empty array", body["errors"])
	}
}

// A validation naming a stale version or hash is refused: a verdict must not
// be attached to content the caller did not check.
func TestValidateDraftRefusesAMovedCut(t *testing.T) {
	_, id, hash, version := newValidateEnv(t)
	rec := httptest.NewRecorder()
	v2handler.ValidateDraft(rec, validateReq(id,
		formatInt(version+1), hash, "idem-key-validate-stale"))
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", rec.Code)
	}
}

// No idempotency key is refused before the store is touched.
func TestValidateDraftRequiresAnIdempotencyKey(t *testing.T) {
	_, id, hash, version := newValidateEnv(t)
	rec := httptest.NewRecorder()
	v2handler.ValidateDraft(rec, validateReq(id, formatInt(version), hash, ""))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

func formatInt(n int64) string { return strconv.FormatInt(n, 10) }

// A retried validation with the same key returns the same credential, not a
// second one for the same cut.
func TestValidateDraftIsIdempotent(t *testing.T) {
	_, id, hash, version := newValidateEnv(t)
	key := "idem-key-validate-replay-001"
	var firstID string
	for i := 0; i < 2; i++ {
		rec := httptest.NewRecorder()
		v2handler.ValidateDraft(rec, validateReq(id,
			formatInt(version), hash, key))
		if rec.Code != http.StatusOK {
			t.Fatalf("attempt %d status = %d, body = %s", i, rec.Code, rec.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		vid, _ := body["id"].(string)
		if i == 0 {
			firstID = vid
			if rec.Header().Get("Idempotency-Replayed") != "" {
				t.Fatal("the first validation was marked as a replay")
			}
		} else {
			if rec.Header().Get("Idempotency-Replayed") != "true" {
				t.Fatal("a replay was not marked as such")
			}
			if vid != firstID || vid == "" {
				t.Fatalf("replay minted a second validation: %s vs %s", firstID, vid)
			}
		}
	}
}
