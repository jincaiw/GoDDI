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

func TestCreateDNSForwarderAppendsToDraft(t *testing.T) {
	db := newControlServices(t)
	ds := configdraft.New(db)
	v2handler.SetDraftService(ds)
	t.Cleanup(func() { v2handler.SetDraftService(nil) })
	d, err := ds.Create("dns_forwarder", "forwarders", 0, json.RawMessage(`[]`), "alice")
	if err != nil {
		t.Fatal(err)
	}

	body := `{"name":"up","suffix":".","upstreams":["1.1.1.1"],"transport":"dot"}`
	r := httptest.NewRequest(http.MethodPost, "/api/v2/dns/forwarders", bytes.NewBufferString(body))
	r.Header.Set("X-Draft-Id", d.ID)
	r.Header.Set("X-Draft-If-Match", d.ETag())
	r.Header.Set("Idempotency-Key", "idem-key-create-fwd-001")
	rec := httptest.NewRecorder()
	v2handler.CreateDNSForwarder(rec, r)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var created map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}

	dumpResponse(t, "postDnsForwarders", rec.Body.Bytes())
	if created["transport"] != "dot" {
		t.Fatalf("created forwarder = %v", created)
	}
	if len(created) != 6 {
		t.Fatalf("created forwarder has %d properties, want 6: %v", len(created), created)
	}
	// The live forwarder table is untouched.
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM dns_forwarders`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("a live forwarder was created: count = %d", count)
	}
}

// doq is in the contract enum and the product has an encrypted transport path
// for it, so it must be accepted rather than silently rejected.
func TestCreateDNSForwarderAcceptsAllTransports(t *testing.T) {
	db := newControlServices(t)
	ds := configdraft.New(db)
	v2handler.SetDraftService(ds)
	t.Cleanup(func() { v2handler.SetDraftService(nil) })
	d, err := ds.Create("dns_forwarder", "forwarders", 0, json.RawMessage(`[]`), "alice")
	if err != nil {
		t.Fatal(err)
	}
	for i, tr := range []string{"udp", "tcp", "dot", "doh", "doq"} {
		body, _ := json.Marshal(map[string]any{
			"name": "f" + tr, "suffix": ".", "upstreams": []string{"1.1.1.1"}, "transport": tr,
		})
		r := httptest.NewRequest(http.MethodPost, "/api/v2/dns/forwarders", bytes.NewReader(body))
		r.Header.Set("X-Draft-Id", d.ID)
		r.Header.Set("X-Draft-If-Match", d.ETag())
		r.Header.Set("Idempotency-Key", "idem-key-fwd-"+tr)
		rec := httptest.NewRecorder()
		v2handler.CreateDNSForwarder(rec, r)
		if rec.Code != http.StatusCreated {
			t.Fatalf("transport %s status = %d, body = %s", tr, rec.Code, rec.Body.String())
		}
		d, _ = ds.Get(d.ID) // advance to the new ETag for the next iteration
		_ = i
	}
}
