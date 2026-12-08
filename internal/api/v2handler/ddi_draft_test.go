package v2handler_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/api/v2handler"
	"github.com/jincaiw/GoDDI/internal/configdraft"
	"github.com/jincaiw/GoDDI/internal/ipam/subnet"
)

func TestDDIDraftAppendsRealGeneratedScope(t *testing.T) {
	db := newControlServices(t)
	ds := configdraft.New(db)
	v2handler.SetDraftService(ds)
	prevIPAM := handler.IPAMServices
	handler.IPAMServices = &handler.IPAMServiceContainer{
		DB: db, SubnetMgr: subnet.NewManager(db),
	}
	t.Cleanup(func() {
		v2handler.SetDraftService(nil)
		handler.IPAMServices = prevIPAM
	})

	sid := uuid.New().String()
	spaceID := seedSpace(t, db)
	if _, err := db.Exec(`INSERT INTO ipam_subnets (id, space_id, name, cidr, kind) VALUES (?, ?, 's', '192.0.2.0/24', 'SUBNET')`, sid, spaceID); err != nil {
		t.Fatal(err)
	}
	d, err := ds.Create("ipam_subnet", sid, 0, json.RawMessage(`[]`), "alice")
	if err != nil {
		t.Fatal(err)
	}

	body, _ := json.Marshal(map[string]string{"name": "generated"})
	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/ipam/subnets/{id}/ddi-draft": v2handler.CreateIPAMSubnetDDIDraft,
	})
	r := httptest.NewRequest(http.MethodPost, "/api/v2/ipam/subnets/"+sid+"/ddi-draft",
		bytes.NewReader(body))
	r.Header.Set("X-Draft-Id", d.ID)
	r.Header.Set("X-Draft-If-Match", d.ETag())
	r.Header.Set("Idempotency-Key", "idem-key-ddi-draft-001")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	// Exactly one JSON object: no double response from a nested handler.
	var job v2handler.Job
	if err := json.Unmarshal(rec.Body.Bytes(), &job); err != nil {
		t.Fatalf("body is not a single job: %v; body = %s", err, rec.Body.String())
	}

	dumpResponse(t, "postIpamSubnetsIdDdiDraft", rec.Body.Bytes())
	if job.Status != "succeeded" || job.CommitState != "committed" {
		t.Fatalf("job = %+v", job)
	}
	if rec.Header().Get("Location") == "" || rec.Header().Get("X-Draft-ETag") == "" {
		t.Fatalf("missing Location or X-Draft-ETag: %v", rec.Header())
	}
	updated, _ := ds.Get(d.ID)
	var items []map[string]any
	if err := json.Unmarshal(updated.Content, &items); err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Fatalf("draft items = %d, want 1", len(items))
	}
	if items[0]["subnet"] != "192.0.2.0/24" || items[0]["generatedFromSubnet"] != sid {
		t.Fatalf("generated scope = %v", items[0])
	}
	start, _ := items[0]["startIp"].(string)
	if !strings.HasPrefix(start, "192.0.2.") {
		t.Fatalf("startIp = %q, want a real host from the subnet", start)
	}
}
