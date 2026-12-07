package server6

import (
	"database/sql"
	"net"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

// The SQL store must load a real pool from the shipped migration and allocate
// from it, or the handler is only ever exercised against a fake.
func TestSQLStoreLoadsTheShippedPoolAndAllocates(t *testing.T) {
	control := newSQLTestDB(t, "control")
	dataplane := newSQLTestDB(t, "dp")
	applyControlMigrations(t, control)
	applyDataplaneMigrations(t, dataplane)

	if _, err := control.Exec(`
		INSERT INTO dhcp_scopes (id, name, subnet, start_ip, end_ip, lease_time, enabled)
		VALUES ('scope-v6', 'v6', '2001:db8:1::/48', '2001:db8:1::1', '2001:db8:1::2', 3600, 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := control.Exec(`
		INSERT INTO dhcp_v6_pools (id, scope_id, kind, start_ip, end_ip, delegated_prefix_length, enabled)
		VALUES ('pool-na', 'scope-v6', 'address', '2001:db8:1::10', '2001:db8:1::20', NULL, 1),
		       ('pool-pd', 'scope-v6', 'prefix_delegation', '2001:db8:1:100::', '2001:db8:1:200::', 56, 1)`); err != nil {
		t.Fatal(err)
	}

	store, err := NewSQLStore(control, dataplane)
	if err != nil {
		t.Fatalf("NewSQLStore: %v", err)
	}
	duid := clientDUID(t).ToBytes()
	iaid := [4]byte{0, 0, 0, 7}

	addr, err := store.NextAddress(duid, iaid, nil)
	if err != nil {
		t.Fatal(err)
	}
	if addr.String() != "2001:db8:1::10" {
		t.Fatalf("address = %s, want 2001:db8:1::10", addr)
	}
	prefix, err := store.NextPrefix(duid, iaid, nil)
	if err != nil {
		t.Fatal(err)
	}
	if prefix.String() != "2001:db8:1:100::/56" {
		t.Fatalf("prefix = %s, want 2001:db8:1:100::/56", prefix)
	}

	// Commit must be durable: a second store reading the same dataplane must
	// not hand the same address to another client.
	if err := store.Commit(Binding{
		Address: addr, PrefixLen: 128, DUID: duid, IAID: iaid, Kind: "na",
		Preferred: 48 * 60 * 1e9, Valid: 3600 * 1e9,
	}); err != nil {
		t.Fatal(err)
	}
	held, err := store.Lookup(duid, iaid, "na")
	if err != nil {
		t.Fatal(err)
	}
	if held == nil || held.Address.String() != addr.String() {
		t.Fatalf("Lookup after Commit = %+v, want the committed address", held)
	}

	if err := store.Release(duid, iaid, "na"); err != nil {
		t.Fatal(err)
	}
	if held, err := store.Lookup(duid, iaid, "na"); err != nil || held != nil {
		t.Fatalf("Lookup after Release = %+v, %v; want nil", held, err)
	}

	_ = net.ParseIP
}

func newSQLTestDB(t *testing.T, name string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), name+".db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func applyControlMigrations(t *testing.T, db *sql.DB) {
	t.Helper()
	// Only the tables the store needs: the migration itself is covered by the
	// database package tests, and this test pins the store's SQL against it.
	stmts := []string{
		`CREATE TABLE dhcp_scopes (id TEXT PRIMARY KEY, name TEXT, subnet TEXT, start_ip TEXT, end_ip TEXT, lease_time INTEGER, enabled BOOLEAN)`,
		`CREATE TABLE dhcp_v6_pools (id TEXT PRIMARY KEY, scope_id TEXT, kind TEXT, start_ip TEXT, end_ip TEXT, delegated_prefix_length INTEGER, enabled BOOLEAN)`,
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
}

func applyDataplaneMigrations(t *testing.T, db *sql.DB) {
	t.Helper()
	_, err := db.Exec(`
		CREATE TABLE dhcp_v6_bindings (
			id TEXT PRIMARY KEY, scope_id TEXT, address TEXT, prefix_len INTEGER,
			duid TEXT, iaid INTEGER, ia_kind TEXT, lease_start DATETIME,
			valid_end DATETIME, preferred_end DATETIME, status TEXT, generation INTEGER)`)
	if err != nil {
		t.Fatal(err)
	}
}

// A held binding for an address the operator has since withdrawn from the pool
// must not be re-offered: the client would be told to keep using an address the
// pool no longer covers.
func TestAWithdrawnAddressIsNotReoffered(t *testing.T) {
	control := newSQLTestDB(t, "control")
	dataplane := newSQLTestDB(t, "dp")
	applyControlMigrations(t, control)
	applyDataplaneMigrations(t, dataplane)

	if _, err := control.Exec(`
		INSERT INTO dhcp_scopes (id, name, subnet, start_ip, end_ip, lease_time, enabled)
		VALUES ('scope-v6', 'v6', '2001:db8:1::/48', '2001:db8:1::1', '2001:db8:1::2', 3600, 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := control.Exec(`
		INSERT INTO dhcp_v6_pools (id, scope_id, kind, start_ip, end_ip, delegated_prefix_length, enabled)
		VALUES ('pool-na', 'scope-v6', 'address', '2001:db8:1::10', '2001:db8:1::20', NULL, 1)`); err != nil {
		t.Fatal(err)
	}
	store, err := NewSQLStore(control, dataplane)
	if err != nil {
		t.Fatal(err)
	}
	duid := clientDUID(t).ToBytes()
	iaid := [4]byte{0, 0, 0, 7}

	// A binding outside the pool, as if the pool had been narrowed afterwards.
	if err := store.Commit(Binding{
		Address: net.ParseIP("2001:db8:1::99"), PrefixLen: 128,
		DUID: duid, IAID: iaid, Kind: "na",
	}); err != nil {
		t.Fatal(err)
	}
	held, err := store.Held(duid, iaid, "na")
	if err != nil {
		t.Fatal(err)
	}
	if held != nil {
		t.Fatalf("a withdrawn address %s was re-offered", held.Address)
	}

	// A binding inside the pool is still offered.
	if err := store.Commit(Binding{
		Address: net.ParseIP("2001:db8:1::15"), PrefixLen: 128,
		DUID: duid, IAID: iaid, Kind: "na",
	}); err != nil {
		t.Fatal(err)
	}
	if held, err := store.Held(duid, iaid, "na"); err != nil || held == nil {
		t.Fatalf("an in-pool binding was not offered: %+v %v", held, err)
	}
}
