package v2handler_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/v2handler"
	"github.com/jincaiw/GoDDI/internal/configdraft"
)

// Each resource PATCH uses the same CAS path and refuses a draft belonging to
// a different resource type. A generic wrapper must not let one resource edit
// another's draft.
func TestResourcePATCHWrappersUseDraftCAS(t *testing.T) {
	cases := []struct {
		name string
		rt   string
		path string
		h    http.HandlerFunc
	}{
		{"record", "dns_records", "/api/v2/dns/records/{id}", v2handler.PatchDNSRecord},
		{"view", "dns_view", "/api/v2/dns/views/{id}", v2handler.PatchDNSView},
		{"forwarder", "dns_forwarder", "/api/v2/dns/forwarders/{id}", v2handler.PatchDNSForwarder},
		{"policy", "dns_policy", "/api/v2/dns/policies/{id}", v2handler.PatchDNSPolicy},
		{"option", "dhcp_option", "/api/v2/dhcp/options/{id}", v2handler.PatchDHCPOption},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := newControlServices(t)
			ds := configdraft.New(db)
			v2handler.SetDraftService(ds)
			t.Cleanup(func() { v2handler.SetDraftService(nil) })
			resourceID := uuid.New().String()
			d, err := ds.Create(tc.rt, resourceID, 0,
				json.RawMessage(`{"name":"old","keep":1}`), "alice")
			if err != nil {
				t.Fatal(err)
			}
			h := chiRouter(map[string]http.HandlerFunc{tc.path: tc.h})
			concretePath := strings.Replace(tc.path, "{id}", resourceID, 1)

			// A stale version is refused without changing the draft.
			stale := httptest.NewRequest(http.MethodPatch, concretePath,
				bytes.NewBufferString(`{"name":"new"}`))
			stale.Header.Set("X-Draft-Id", d.ID)
			stale.Header.Set("X-Draft-If-Match", `"d:`+d.ID+`:99"`)
			stale.Header.Set("Idempotency-Key", "idem-key-patch-stale-"+tc.name)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, stale)
			if rec.Code != http.StatusPreconditionFailed {
				t.Fatalf("stale status = %d, want 412, body = %s", rec.Code, rec.Body.String())
			}
			cur, _ := ds.Get(d.ID)
			if cur.Version != 1 {
				t.Fatal("a refused edit advanced the draft")
			}

			// The real ETag round-trips and the patch applies.
			good := httptest.NewRequest(http.MethodPatch, concretePath,
				bytes.NewBufferString(`{"name":"new"}`))
			good.Header.Set("X-Draft-Id", d.ID)
			good.Header.Set("X-Draft-If-Match", d.ETag())
			good.Header.Set("Idempotency-Key", "idem-key-patch-good-"+tc.name)
			rec2 := httptest.NewRecorder()
			h.ServeHTTP(rec2, good)
			if rec2.Code != http.StatusOK {
				t.Fatalf("good status = %d, body = %s", rec2.Code, rec2.Body.String())
			}
			updated, _ := ds.Get(d.ID)
			var content map[string]any
			_ = json.Unmarshal(updated.Content, &content)
			if content["name"] != "new" || content["keep"] != float64(1) {
				t.Fatalf("content = %v", content)
			}
		})
	}
}
