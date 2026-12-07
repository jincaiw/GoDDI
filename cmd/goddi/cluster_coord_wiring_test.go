package main

import (
	"database/sql"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/jincaiw/GoDDI/internal/clustercoord"
	"github.com/jincaiw/GoDDI/internal/config"
)

// The coordinator has to be constructible from configuration alone, and its
// durable state has to come from the control database. This test pins the wiring
// that makes the ADR-0005 package live code instead of a library nobody calls.
func TestNewClusterCoordinatorWiresConfigToDurableState(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "goddi.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE cluster_coord_state (
		id INTEGER PRIMARY KEY CHECK (id = 1),
		term INTEGER NOT NULL DEFAULT 0,
		voted_for TEXT NOT NULL DEFAULT '',
		epoch INTEGER NOT NULL DEFAULT 0,
		leader TEXT NOT NULL DEFAULT '',
		updated_at DATETIME NOT NULL DEFAULT (datetime('now')))`); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{}
	cfg.ClusterCoord = config.ClusterCoordConfig{
		Enabled:                  true,
		NodeID:                   "a",
		Members:                  "a,b,c:witness",
		ElectionTimeoutSeconds:   7,
		HeartbeatIntervalSeconds: 1,
	}
	coord, err := newClusterCoordinator(cfg, db)
	if err != nil {
		t.Fatalf("building the coordinator: %v", err)
	}
	if coord.Role() != clustercoord.RoleFollower {
		t.Fatalf("a fresh node must start as a follower, got %s", coord.Role())
	}

	// Winning an election must persist the epoch, so the fence survives a
	// restart.
	req, err := coord.BeginElection()
	if err != nil {
		t.Fatal(err)
	}
	if err := coord.ResolveElectionFrom(req.Term, []clustercoord.VoteFrom{
		{From: "b", VoteResponse: clustercoord.VoteResponse{Term: req.Term, Granted: true}},
	}); err != nil {
		t.Fatalf("a majority of three must win: %v", err)
	}
	epoch := coord.Epoch()
	if epoch == 0 {
		t.Fatal("winning the lease must advance the epoch")
	}

	// A second coordinator over the same database is the restart. It must see
	// the epoch that was persisted, not zero.
	again, err := newClusterCoordinator(cfg, db)
	if err != nil {
		t.Fatal(err)
	}
	if again.Epoch() != epoch {
		t.Fatalf("restart lost the epoch: got %d, want %d", again.Epoch(), epoch)
	}
	if again.Role() == clustercoord.RoleLeader {
		t.Fatal("a restarted node must not assume it still holds the lease")
	}
}

// A membership the configuration layer refuses must not reach the coordinator.
func TestNewClusterCoordinatorRefusesBadMembership(t *testing.T) {
	cfg := &config.Config{}
	cfg.ClusterCoord = config.ClusterCoordConfig{Enabled: true, NodeID: "a", Members: "a,,b"}
	if _, err := newClusterCoordinator(cfg, nil); err == nil {
		t.Fatal("an empty membership entry was accepted")
	}
}
