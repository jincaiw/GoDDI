package main

import (
	"database/sql"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/jincaiw/GoDDI/internal/config"
)

// A multi-node membership must produce a driver with a real transport, and a
// membership with a peer that has no address must be refused. The second case is
// the one that matters: a coordinator that silently drops a voter runs an
// election over a smaller majority than the operator configured.
func TestMultiNodeDriverRequiresAPeerChannel(t *testing.T) {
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
		Enabled: true, NodeID: "a", Members: "a,b,c:witness",
		Peers:     "b=http://node-b:6080",
		PeerToken: "shared-token-0123456789",
	}
	coord, err := newClusterCoordinator(cfg, db)
	if err != nil {
		t.Fatal(err)
	}
	driver, err := newClusterCoordDriver(cfg, coord)
	if err != nil {
		t.Fatalf("a complete multi-node configuration must produce a driver: %v", err)
	}
	if driver.Transport == nil {
		t.Fatal("a multi-node driver must have a transport")
	}
	if len(driver.Peers) != 2 {
		t.Fatalf("driver peers = %v, want both non-self members", driver.Peers)
	}

	// A peer with no address is refused by configuration validation, which runs
	// before the driver is built.
	broken := &config.Config{}
	broken.ClusterCoord = config.ClusterCoordConfig{
		Enabled: true, NodeID: "a", Members: "a,b,c:witness",
		Peers: "c=http://node-c:6080", PeerToken: "t",
	}
	if err := broken.ClusterCoord.Validate(); err == nil {
		t.Fatal("a data member with no peer address was accepted")
	}
}
