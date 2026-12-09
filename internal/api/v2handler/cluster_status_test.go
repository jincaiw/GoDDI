package v2handler_test

import (
	"encoding/json"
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

// The node inventory stays 501: an empty list would claim "the cluster has no
// nodes", which is a different statement from "no inventory is served".
func TestClusterNodesStaysNotImplemented(t *testing.T) {
	db := newControlServices(t)
	previous := handler.SystemServices
	handler.SystemServices = &handler.SystemServiceContainer{DB: db}
	t.Cleanup(func() { handler.SystemServices = previous })

	r := httptest.NewRequest(http.MethodGet, "/api/v2/cluster/nodes", nil)
	rec := httptest.NewRecorder()
	v2handler.GetClusterNodes(rec, r)
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501", rec.Code)
	}
	dumpProblem(t, "getClusterNodes-501", rec)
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
