package v2handler_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/v2handler"
	"github.com/jincaiw/GoDDI/internal/configdraft"
)

func TestCreateDNSZoneAppendsToDraft(t *testing.T) {
	db := newControlServices(t)
	ds := configdraft.New(db)
	v2handler.SetDraftService(ds)
	t.Cleanup(func() { v2handler.SetDraftService(nil) })
	d, err := ds.Create("dns_zone", "zones", 0, json.RawMessage(`[]`), "alice")
	if err != nil {
		t.Fatal(err)
	}

	vid := uuid.New().String()
	body, _ := json.Marshal(map[string]any{
		"name": "example.", "kind": "primary", "defaultTtl": 300,
		"viewId": vid, "primaries": []map[string]any{{"host": "ns.example.", "port": 53}},
	})
	r := httptest.NewRequest(http.MethodPost, "/api/v2/dns/zones", bytes.NewReader(body))
	r.Header.Set("X-Draft-Id", d.ID)
	r.Header.Set("X-Draft-If-Match", d.ETag())
	r.Header.Set("Idempotency-Key", "idem-key-create-zone-001")
	rec := httptest.NewRecorder()
	v2handler.CreateDNSZone(rec, r)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var created map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}

	dumpResponse(t, "postDnsZones", rec.Body.Bytes())
	if created["kind"] != "primary" || created["viewId"] != vid {
		t.Fatalf("created zone = %v", created)
	}
	if created["defaultTtl"] != float64(300) {
		t.Fatalf("defaultTtl = %v", created["defaultTtl"])
	}
	// Live zone table untouched.
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM dns_zones`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("a live zone was created: count = %d", count)
	}
}

func TestCreateDNSZoneRejectsInvalidKindAndEndpoint(t *testing.T) {
	newDraftWriteEnv(t)
	for _, tc := range []struct {
		name string
		body map[string]any
	}{
		{"bad-kind", map[string]any{"name": "x.", "kind": "master", "defaultTtl": 300}},
		{"bad-ttl", map[string]any{"name": "x.", "kind": "primary", "defaultTtl": -1}},
		{"bad-endpoint", map[string]any{
			"name": "x.", "kind": "secondary", "defaultTtl": 300,
			"primaries": []map[string]any{{"host": "ns", "port": 70000}},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, _ := json.Marshal(tc.body)
			r := httptest.NewRequest(http.MethodPost, "/api/v2/dns/zones", bytes.NewReader(body))
			r.Header.Set("Idempotency-Key", "idem-key-zone-"+tc.name)
			rec := httptest.NewRecorder()
			v2handler.CreateDNSZone(rec, r)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", rec.Code)
			}
		})
	}
}

// A retry after a lost response carries the CAS the caller read before the
// first attempt. SPEC §211 requires the stored command to be looked up before
// the CAS: replaying the same key and input must return the object that was
// created, not a 412 naming a version the caller never saw.
func TestCreateInDraftReplaysBeforeCAS(t *testing.T) {
	db := newControlServices(t)
	ds := configdraft.New(db)
	v2handler.SetDraftService(ds)
	t.Cleanup(func() { v2handler.SetDraftService(nil) })
	d, err := ds.Create("dns_zone", "zones", 0, json.RawMessage(`[]`), "alice")
	if err != nil {
		t.Fatal(err)
	}
	body := `{"name":"retry.test.","kind":"primary","defaultTtl":300}`
	send := func(key string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/api/v2/dns/zones", strings.NewReader(body))
		r.Header.Set("X-Draft-Id", d.ID)
		r.Header.Set("X-Draft-If-Match", d.ETag())
		r.Header.Set("Idempotency-Key", key)
		rec := httptest.NewRecorder()
		v2handler.CreateDNSZone(rec, r)
		return rec
	}
	first := send("idem-key-zone-replay-0001")
	if first.Code != http.StatusCreated {
		t.Fatalf("first status = %d, body = %s", first.Code, first.Body.String())
	}
	replay := send("idem-key-zone-replay-0001")
	if replay.Code != http.StatusCreated {
		t.Fatalf("replay status = %d, want 201; body = %s", replay.Code, replay.Body.String())
	}
	var firstObj, replayObj map[string]any
	if err := json.Unmarshal(first.Body.Bytes(), &firstObj); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(replay.Body.Bytes(), &replayObj); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(firstObj) != fmt.Sprint(replayObj) {
		t.Fatalf("replay returned a different object: %s vs %s",
			replay.Body.String(), first.Body.String())
	}
	if replay.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatal("replay was not marked Idempotency-Replayed")
	}
	// The change set still holds exactly one element: the command ran once.
	cur, _ := ds.Get(d.ID)
	var items []any
	if err := json.Unmarshal(cur.Content, &items); err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Fatalf("the replay appended %d changes, want 1", len(items))
	}
	// Reusing the key with a different body must conflict, not replay.
	r := httptest.NewRequest(http.MethodPost, "/api/v2/dns/zones",
		strings.NewReader(`{"name":"other.test.","kind":"primary","defaultTtl":300}`))
	r.Header.Set("X-Draft-Id", d.ID)
	r.Header.Set("X-Draft-If-Match", d.ETag())
	r.Header.Set("Idempotency-Key", "idem-key-zone-replay-0001")
	rec := httptest.NewRecorder()
	v2handler.CreateDNSZone(rec, r)
	if rec.Code != http.StatusConflict {
		t.Fatalf("different content: status = %d, want 409; body = %s",
			rec.Code, rec.Body.String())
	}
}
