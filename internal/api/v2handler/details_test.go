package v2handler_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/v2handler"
	"github.com/jincaiw/GoDDI/internal/configdraft"
	"github.com/jincaiw/GoDDI/internal/configver"
)

func chiReq(path string) *http.Request {
	return httptest.NewRequest(http.MethodGet, path, nil)
}

// A detail response is the bare object, not a one-item list. The contract's
// detail schema has no items/nextCursor, so wrapping would fail it.
func TestGetZoneReturnsTheBareObject(t *testing.T) {
	db := newZoneServices(t)
	id := seedZone(t, db, "detail.test.", "primary", 600, 9)

	rec := httptest.NewRecorder()
	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/dns/zones/{id}": v2handler.GetZone,
	})
	h.ServeHTTP(rec, chiReq("/api/v2/dns/zones/"+id))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var raw map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}

	dumpResponse(t, "getDnsZonesId", rec.Body.Bytes())
	if len(raw) != 5 {
		t.Fatalf("detail has %d properties, want the bare 5: %v", len(raw), raw)
	}
	if _, ok := raw["items"]; ok {
		t.Fatal("a detail response carried an items envelope")
	}
	if raw["revision"] != "9" || raw["defaultTtl"] != float64(600) {
		t.Fatalf("detail = %v", raw)
	}
}

// A non-UUID id is a bad request, and a missing one is a 404 problem, not an
// empty object that a client could mistake for a real zone.
func TestDetailRefusals(t *testing.T) {
	db := newZoneServices(t)
	_ = db
	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/dns/zones/{id}": v2handler.GetZone,
	})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, chiReq("/api/v2/dns/zones/not-a-uuid"))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("non-UUID id status = %d", rec.Code)
	}

	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, chiReq("/api/v2/dns/zones/"+uuid.New().String()))
	if rec2.Code != http.StatusNotFound {
		t.Fatalf("missing id status = %d", rec2.Code)
	}
	if ct := rec2.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Fatalf("a 404 is not a problem document: %q", ct)
	}
}

// The subnet detail derives container from kind and reports the topology
// revision, exactly as the list does.
func TestGetSubnetDetail(t *testing.T) {
	db := newIPAMDB(t)
	spaceID := seedSpace(t, db)
	id := seedSubnet(t, db, spaceID, "10.4.0.0/16", "CONTAINER", 4)

	rec := httptest.NewRecorder()
	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/ipam/subnets/{id}": v2handler.GetSubnet,
	})
	h.ServeHTTP(rec, chiReq("/api/v2/ipam/subnets/"+id))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var body v2handler.Subnet
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}

	dumpResponse(t, "getIpamSubnetsId", rec.Body.Bytes())
	if !body.Container || body.Revision != "4" || body.CIDR != "10.4.0.0/16" {
		t.Fatalf("detail = %+v", body)
	}
}

// The v2 Draft object carries the contract's nine required fields and no
// extras. A state that cannot be inferred is never claimed: reporting
// "published" for a draft that was only saved would be a lie about what
// reached the data plane.
func TestGetDraftReturnsTheContractShape(t *testing.T) {
	db := newControlServices(t)
	ds := configdraft.New(db)
	v2handler.SetDraftService(ds)
	t.Cleanup(func() { v2handler.SetDraftService(nil) })

	d, err := ds.Create("dns_zone", "zone-1", 7,
		json.RawMessage(`{"schema":1,"value":"x"}`), "alice")
	if err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/config/drafts/{id}": v2handler.GetDraft,
	})
	h.ServeHTTP(rec, chiReq("/api/v2/config/drafts/"+d.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var raw map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}

	dumpResponse(t, "getConfigDraftsId", rec.Body.Bytes())
	for _, k := range []string{"id", "baseRevision", "draftVersion", "label",
		"contentHash", "state", "validationId", "publishedRevision", "updatedAt"} {
		if _, ok := raw[k]; !ok {
			t.Fatalf("draft is missing %q: %v", k, raw)
		}
	}
	if len(raw) != 9 {
		t.Fatalf("draft has %d properties, want the 9 the contract declares: %v", len(raw), raw)
	}
	if raw["baseRevision"] != "7" || raw["draftVersion"] != "1" {
		t.Fatalf("draft = %v", raw)
	}
	if raw["state"] != "editing" {
		t.Fatalf("an unvalidated draft has state %v, want editing", raw["state"])
	}
	if raw["validationId"] != nil || raw["publishedRevision"] != nil {
		t.Fatalf("an unvalidated unpublished draft claimed more than it holds: %v", raw)
	}
}

// A validated draft reports the validation id and the validated state, and the
// list endpoint scopes to one resource so no cross-resource read occurs.
func TestADraftValidationIsReportedAndTheListIsScoped(t *testing.T) {
	db := newControlServices(t)
	ds := configdraft.New(db)
	v2handler.SetDraftService(ds)
	t.Cleanup(func() { v2handler.SetDraftService(nil) })

	d, err := ds.Create("dns_zone", "zone-1", 0, json.RawMessage(`{"x":1}`), "alice")
	if err != nil {
		t.Fatal(err)
	}
	other, err := ds.Create("dns_zone", "zone-2", 0, json.RawMessage(`{"y":2}`), "bob")
	if err != nil {
		t.Fatal(err)
	}
	v, err := ds.Validate(d.ID, true, "", "alice")
	if err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/config/drafts/{id}": v2handler.GetDraft,
	})
	h.ServeHTTP(rec, chiReq("/api/v2/config/drafts/"+d.ID))
	var got v2handler.Draft
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.State != "validated" || got.ValidationID == nil || *got.ValidationID != v.ID {
		t.Fatalf("validated draft = %+v, want validation %s", got, v.ID)
	}

	listRec := httptest.NewRecorder()
	v2handler.ListDrafts(listRec, httptest.NewRequest(http.MethodGet,
		"/api/v2/config/drafts?resourceType=dns_zone&resourceId=zone-1", nil))
	var list v2handler.DraftList
	if err := json.Unmarshal(listRec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 1 || list.Items[0].ID != d.ID {
		t.Fatalf("the list was not scoped to one resource: %+v", list.Items)
	}
	_ = other
}

// A list without a resource filter is refused: a draft from any resource would
// otherwise be visible.
func TestADraftListWithoutAResourceIsRefused(t *testing.T) {
	db := newControlServices(t)
	v2handler.SetDraftService(configdraft.New(db))
	t.Cleanup(func() { v2handler.SetDraftService(nil) })
	rec := httptest.NewRecorder()
	v2handler.ListDrafts(rec, httptest.NewRequest(http.MethodGet, "/api/v2/config/drafts", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

// The v2 Revision maps the control-plane status onto the contract enum and
// never invents a node receipt.
func TestGetRevisionReturnsTheContractShape(t *testing.T) {
	db := newControlServices(t)
	svc := configver.NewService(db)
	v2handler.SetConfigverService(svc)
	t.Cleanup(func() { v2handler.SetConfigverService(nil) })

	// Publish a real revision so the row is genuine.
	if err := svc.Register(configver.NewDHCPScopeAdapter()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO dhcp_scopes (id, name, subnet, start_ip, end_ip)
		VALUES ('scope-r', 'scope-r', '192.0.2.0/24', '192.0.2.10', '192.0.2.20')`); err != nil {
		t.Fatal(err)
	}
	res, err := svc.Publish(configver.PublishRequest{
		ResourceType: configver.ResourceDHCPScope, ResourceID: "scope-r",
		Content: json.RawMessage(`{"schema":1,"name":"scope-r","subnet":"192.0.2.0/24",` +
			`"start_ip":"192.0.2.10","end_ip":"192.0.2.200"}`),
		ExpectedRevision: 0, Actor: "alice",
	})
	if err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/config/revisions/{id}": v2handler.GetRevision,
	})
	h.ServeHTTP(rec, chiReq("/api/v2/config/revisions/"+res.Revision.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var raw map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"id", "revision", "hash", "state", "nodeReceipts"} {
		if _, ok := raw[k]; !ok {
			t.Fatalf("revision is missing %q: %v", k, raw)
		}
	}
	if len(raw) != 5 {
		t.Fatalf("revision has %d properties, want the 5 the contract declares: %v", len(raw), raw)
	}
	if raw["state"] != "partial" {
		t.Fatalf("a staged revision has state %v, want partial", raw["state"])
	}
	receipts, _ := raw["nodeReceipts"].([]any)
	if len(receipts) != 0 {
		t.Fatalf("node receipts were invented: %v", receipts)
	}
}

// parseLogTime produces the contract's date-time. An unreadable value is
// dropped, not emitted as an invalid date-time.
func TestQueryLogTimestampsAreRFC3339(t *testing.T) {
	db := newControlServices(t)
	if _, err := db.Exec(`
		INSERT INTO dns_query_logs (id, client_ip, client_port, protocol, query_name,
			query_type, response_code, response_time_ms, created_at)
		VALUES ('11111111-2222-3333-4444-555555555555', '192.0.2.137', 53000, 'udp',
			'www.example.test.', 'A', 'NOERROR', 1.5, '2026-01-01 00:00:00')`); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	v2handler.ListQueryLogs(rec, httptest.NewRequest(http.MethodGet, "/api/v2/dns/query-logs", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Items []v2handler.QueryLog `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Items) != 1 {
		t.Fatalf("items = %d, want 1", len(body.Items))
	}
	it := body.Items[0]
	if _, err := time.Parse(time.RFC3339, it.ReceivedAt); err != nil {
		t.Fatalf("receivedAt = %q is not RFC 3339: %v", it.ReceivedAt, err)
	}
	// The client address is redacted in a v2 export too.
	if it.Client == "192.0.2.137" {
		t.Fatal("the query log leaked the full client address")
	}
}
