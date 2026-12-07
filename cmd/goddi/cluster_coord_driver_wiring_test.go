package main

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/jincaiw/GoDDI/internal/clustercoord"
	"github.com/jincaiw/GoDDI/internal/config"
)

// The wiring must produce a driver for a single-node membership and refuse one
// for a multi-node membership this release cannot transport. The first keeps a
// one-node deployment working; the second refuses to run an election it would
// always win, which is the split-brain the coordinator exists to prevent.
func TestNewClusterCoordDriverMembershipRules(t *testing.T) {
	solo := &config.Config{}
	solo.ClusterCoord = config.ClusterCoordConfig{Enabled: true, NodeID: "solo", Members: "solo"}
	coord, err := clustercoord.New(clustercoord.Config{
		NodeID: "solo", Members: []clustercoord.Member{{ID: "solo"}},
		ElectionTimeout: time.Second, HeartbeatInterval: 100 * time.Millisecond,
	}, clustercoord.NewMemStore())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := newClusterCoordDriver(solo, coord); err != nil {
		t.Fatalf("a single-node membership must get a driver: %v", err)
	}

	multi := &config.Config{}
	multi.ClusterCoord = config.ClusterCoordConfig{Enabled: true, NodeID: "a", Members: "a,b,c:witness"}
	if _, err := newClusterCoordDriver(multi, coord); err == nil {
		t.Fatal("a multi-node membership was given a driver with no transport")
	}
}

// End to end: the driver started the way serve.go starts it must make the node a
// leader, which is what allows publishing at all. Without this the coordinator is
// a gate that never opens.
func TestCoordinatorDriverReachesLeadershipInProcess(t *testing.T) {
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
		NodeID:                   "solo",
		Members:                  "solo",
		ElectionTimeoutSeconds:   1,
		HeartbeatIntervalSeconds: 1,
	}
	coord, err := newClusterCoordinator(cfg, db)
	if err != nil {
		t.Fatal(err)
	}
	driver, err := newClusterCoordDriver(cfg, coord)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = driver.Run(ctx) }()

	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if coord.Role() == clustercoord.RoleLeader {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if coord.Role() != clustercoord.RoleLeader {
		t.Fatalf("the wired driver did not reach leadership; role is %s", coord.Role())
	}
	if err := coord.AuthorizePublish(coord.Epoch()); err != nil {
		t.Fatalf("an elected leader must authorize publishes: %v", err)
	}
}
