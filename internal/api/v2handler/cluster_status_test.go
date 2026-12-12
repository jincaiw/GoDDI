package v2handler_test

import (
	"context"
	"encoding/json"

	"github.com/go-chi/chi/v5"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/api/v2handler"
)

// A solo node must report real facts on /api/v2/cluster/status: role solo, a
// healthy state, no peer and an observed timestamp. The response is captured
// for the contract gate, so the schema cannot drift.
func TestClusterStatusReportsSoloFacts(t *testing.T) {
	db := newControlServices(t)
	previous := handler.SystemServices
	handler.SystemServices = &handler.SystemServiceContainer{DB: db}
	t.Cleanup(func() { handler.SystemServices = previous })

	r := httptest.NewRequest(http.MethodGet, "/api/v2/cluster/status", nil)
	rec := httptest.NewRecorder()
	v2handler.GetClusterStatus(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}

	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["role"] != "solo" {
		t.Fatalf("role = %v, want solo", body["role"])
	}
	if body["peer"] != nil {
		t.Fatalf("peer = %v, want null on a solo node", body["peer"])
	}
	if body["canBind"] != true {
		t.Fatalf("canBind = %v, want true when not fenced", body["canBind"])
	}
	if body["fenceState"] != "not_required" {
		t.Fatalf("fenceState = %v, want not_required", body["fenceState"])
	}
	if _, ok := body["local"].(map[string]any); !ok {
		t.Fatalf("local cursor missing: %v", body["local"])
	}
	if body["observedAt"] == "" {
		t.Fatal("observedAt is empty")
	}

	dumpResponse(t, "getClusterStatus", rec.Body.Bytes())
}

// Replication status on a solo node reports the same solo facts: there is
// nothing to replicate, and the peer cursor stays null so a client can tell
// "solo" from "paired but stale".
func TestClusterReplicationStatusReportsSoloFacts(t *testing.T) {
	db := newControlServices(t)
	previous := handler.SystemServices
	handler.SystemServices = &handler.SystemServiceContainer{DB: db}
	t.Cleanup(func() { handler.SystemServices = previous })

	r := httptest.NewRequest(http.MethodGet, "/api/v2/cluster/replication-status", nil)
	rec := httptest.NewRecorder()
	v2handler.GetClusterReplication(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["role"] != "solo" || body["peer"] != nil {
		t.Fatalf("role=%v peer=%v, want solo and null peer", body["role"], body["peer"])
	}
	dumpResponse(t, "getClusterReplicationStatus", rec.Body.Bytes())
}

// The node inventory is served from the cluster_nodes table, which migration 006
// has always carried. An empty table now answers with an empty list, because the
// rows are the inventory: "no nodes registered" is a fact about the deployment,
// not a claim that the build has no inventory. The earlier version of this test
// asserted 501 on the reasoning that there was no table behind it, which was
// wrong about the facts.
func TestClusterNodesIsServedFromTheTable(t *testing.T) {
	db := newControlServices(t)
	previous := handler.SystemServices
	handler.SystemServices = &handler.SystemServiceContainer{DB: db}
	t.Cleanup(func() { handler.SystemServices = previous })

	// Empty table: an empty list, nextCursor null.
	r := httptest.NewRequest(http.MethodGet, "/api/v2/cluster/nodes", nil)
	rec := httptest.NewRecorder()
	v2handler.GetClusterNodes(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("empty table status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var empty struct {
		Items      []map[string]any `json:"items"`
		NextCursor *string          `json:"nextCursor"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &empty); err != nil {
		t.Fatalf("empty table: not an envelope: %v", err)
	}
	if len(empty.Items) != 0 || empty.NextCursor != nil {
		t.Fatalf("empty table: items=%v cursor=%v", empty.Items, empty.NextCursor)
	}
	dumpResponse(t, "getClusterNodes-empty", rec.Body.Bytes())

	// A registered node is listed.
	if _, err := db.Exec(`INSERT INTO cluster_nodes (id, name, address, role, status)
		VALUES (?, 'n1', '10.0.0.1', 'primary', 'online')`,
		"11111111-2222-3333-4444-555555555555"); err != nil {
		t.Fatalf("seed a node: %v", err)
	}
	rec2 := httptest.NewRecorder()
	v2handler.GetClusterNodes(rec2, httptest.NewRequest(http.MethodGet, "/api/v2/cluster/nodes", nil))
	if rec2.Code != http.StatusOK {
		t.Fatalf("seeded status = %d: %s", rec2.Code, rec2.Body.String())
	}
	var listed struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &listed); err != nil {
		t.Fatalf("seeded: not an envelope: %v", err)
	}
	if len(listed.Items) != 1 || listed.Items[0]["role"] != "primary" {
		t.Fatalf("seeded: items=%v", listed.Items)
	}
	dumpResponse(t, "getClusterNodes-listed", rec2.Body.Bytes())

	// A row whose id is not a UUID cannot satisfy the contract's Node schema and
	// is skipped with a log, not rewritten into an identifier it does not have.
	if _, err := db.Exec(`INSERT INTO cluster_nodes (id, name, address, role, status)
		VALUES ('legacy-node', 'n2', '10.0.0.2', 'standby', 'offline')`); err != nil {
		t.Fatalf("seed a legacy node: %v", err)
	}
	rec3 := httptest.NewRecorder()
	v2handler.GetClusterNodes(rec3, httptest.NewRequest(http.MethodGet, "/api/v2/cluster/nodes", nil))
	if rec3.Code != http.StatusOK {
		t.Fatalf("legacy status = %d: %s", rec3.Code, rec3.Body.String())
	}
	var legacy struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(rec3.Body.Bytes(), &legacy); err != nil {
		t.Fatalf("legacy: not an envelope: %v", err)
	}
	for _, it := range legacy.Items {
		if it["id"] == "legacy-node" {
			t.Fatalf("a non-UUID row was emitted and would fail the contract's own schema: %v", it)
		}
	}
	if len(legacy.Items) != 1 {
		t.Fatalf("legacy: items=%v, want only the UUID row", legacy.Items)
	}

	// Detail: an unknown id is the contract's 404, and a known one is the object.
	// The detail handler reads its id from the route context, so the requests
	// carry one, exactly as the mounted route would.
	nodeRequest := func(id string) *http.Request {
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("id", id)
		r := httptest.NewRequest(http.MethodGet, "/api/v2/cluster/nodes/"+id, nil)
		return r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, rctx))
	}
	rec4 := httptest.NewRecorder()
	v2handler.GetClusterNode(rec4, nodeRequest("66666666-7777-8888-9999-000000000000"))
	if rec4.Code != http.StatusNotFound {
		t.Fatalf("unknown id status = %d, want 404: %s", rec4.Code, rec4.Body.String())
	}
	rec5 := httptest.NewRecorder()
	v2handler.GetClusterNode(rec5, nodeRequest("11111111-2222-3333-4444-555555555555"))
	if rec5.Code != http.StatusOK {
		t.Fatalf("known id status = %d: %s", rec5.Code, rec5.Body.String())
	}
	var one map[string]any
	if err := json.Unmarshal(rec5.Body.Bytes(), &one); err != nil {
		t.Fatalf("known id: not an object: %v", err)
	}
	if one["id"] != "11111111-2222-3333-4444-555555555555" {
		t.Fatalf("known id: object=%v", one)
	}
}

// When a real HA pair is wired, its provider's snapshot wins over the solo
// defaults, so /cluster/status can never disagree with the dashboard.
func TestClusterStatusPrefersTheInstalledHAProvider(t *testing.T) {
	previous := v2handler.SetOverviewHAProviderForTest(func() v2handler.HaStatus {
		return v2handler.HaStatus{Role: "owner", State: "degraded", Epoch: "7",
			CanBind: false, FenceState: "armed", ConfigState: "replicating"}
	})
	t.Cleanup(previous)

	r := httptest.NewRequest(http.MethodGet, "/api/v2/cluster/status", nil)
	rec := httptest.NewRecorder()
	v2handler.GetClusterStatus(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["role"] != "owner" || body["state"] != "degraded" || body["epoch"] != "7" {
		t.Fatalf("provider snapshot ignored: %v", body)
	}
	if body["canBind"] != false {
		t.Fatalf("canBind = %v, want false for a degraded pair", body["canBind"])
	}
}
