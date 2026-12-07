package v2handler_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jincaiw/GoDDI/internal/api/v2handler"
	"github.com/jincaiw/GoDDI/internal/configdraft"
)

func TestDeleteDraftDiscardsAnUnpublishedDraft(t *testing.T) {
	db := newControlServices(t)
	ds := configdraft.New(db)
	v2handler.SetDraftService(ds)
	t.Cleanup(func() { v2handler.SetDraftService(nil) })
	d, err := ds.Create("dns_zone", "zone-1", 0, json.RawMessage(`{}`), "alice")
	if err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/config/drafts/{id}": v2handler.DeleteDraft,
	})
	h.ServeHTTP(rec, chiReq("/api/v2/config/drafts/"+d.ID))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if _, err := ds.Get(d.ID); err == nil {
		t.Fatal("the draft still exists after deletion")
	}
}

// A published draft is an audit record. Deleting it would erase the link to
// the revision it produced, so it is refused with a conflict.
func TestDeleteDraftRefusesAPublishedDraft(t *testing.T) {
	db := newControlServices(t)
	ds := configdraft.New(db)
	v2handler.SetDraftService(ds)
	t.Cleanup(func() { v2handler.SetDraftService(nil) })
	d, err := ds.Create("dns_zone", "zone-1", 0, json.RawMessage(`{}`), "alice")
	if err != nil {
		t.Fatal(err)
	}
	if err := ds.MarkPublished(d.ID, 5); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/config/drafts/{id}": v2handler.DeleteDraft,
	})
	h.ServeHTTP(rec, chiReq("/api/v2/config/drafts/"+d.ID))
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", rec.Code)
	}
	if _, err := ds.Get(d.ID); err != nil {
		t.Fatalf("a refused delete still removed the draft: %v", err)
	}
}
