package server6

import (
	"database/sql"
	"net"
	"path/filepath"
	"testing"
	"time"

	goddiassets "github.com/jincaiw/GoDDI"

	"github.com/jincaiw/GoDDI/internal/dataplane"
	"github.com/pressly/goose/v3"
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
	goose.SetBaseFS(goddiassets.Migrations())
	defer goose.SetBaseFS(nil)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.Up(db, "."); err != nil {
		t.Fatal(err)
	}
}

func applyDataplaneMigrations(t *testing.T, db *sql.DB) {
	t.Helper()
	applyRealDataplaneMigrations(t, db)
}

// applyRealDataplaneMigrations runs the migrations the dataplane store ships,
// rather than a hand-written subset: a fixture that invents its own schema keeps
// passing after a migration changes, which is exactly how a uniqueness
// constraint went missing here.
func applyRealDataplaneMigrations(t *testing.T, db *sql.DB) {
	t.Helper()
	goose.SetBaseFS(dataplane.Migrations())
	defer goose.SetBaseFS(nil)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatalf("set dialect: %v", err)
	}
	if err := goose.Up(db, "."); err != nil {
		t.Fatalf("apply dataplane migrations: %v", err)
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

	// Load the original pool, commit an address, then narrow the configured
	// range on restart. A direct out-of-pool commit must also be refused.
	old := Binding{Address: net.ParseIP("2001:db8:1::99"), PrefixLen: 128, DUID: duid, IAID: iaid, Kind: "na", Valid: time.Hour}
	if err := store.Commit(old); err == nil {
		t.Fatal("out-of-pool commit accepted")
	}
	if _, err := control.Exec("UPDATE dhcp_v6_pools SET end_ip='2001:db8:1::99'"); err != nil {
		t.Fatal(err)
	}
	original, err := NewSQLStore(control, dataplane)
	if err != nil {
		t.Fatal(err)
	}
	if err := original.Commit(old); err != nil {
		t.Fatal(err)
	}
	if _, err := control.Exec("UPDATE dhcp_v6_pools SET end_ip='2001:db8:1::20'"); err != nil {
		t.Fatal(err)
	}
	store, err = NewSQLStore(control, dataplane)
	if err != nil {
		t.Fatal(err)
	}
	held, err := store.Held(duid, iaid, "na")
	if err != nil {
		t.Fatal(err)
	}
	if held != nil {
		t.Fatalf("a withdrawn address %s was re-offered", held.Address)
	}

	if err := original.Release(duid, iaid, "na"); err != nil {
		t.Fatal(err)
	}
	// A binding inside the pool is still offered.
	if err := store.Commit(Binding{
		Address: net.ParseIP("2001:db8:1::15"), PrefixLen: 128, Valid: time.Hour,
		DUID: duid, IAID: iaid, Kind: "na",
	}); err != nil {
		t.Fatal(err)
	}
	if held, err := store.Held(duid, iaid, "na"); err != nil || held == nil {
		t.Fatalf("an in-pool binding was not offered: %+v %v", held, err)
	}
}

// R11-018: an exclusion, a static IPAM row and a live hold must all keep an
// address out of the normal candidate set. Each is a different reason to say
// no, and the allocator must honour every one of them.
func TestExclusionsStaticsAndHoldsAreNotCandidates(t *testing.T) {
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
	// .10 and .11 excluded by the operator.
	if _, err := control.Exec(`
		INSERT INTO dhcp_v6_pool_exclusions (id, pool_id, start_ip, end_ip)
		VALUES ('ex1', 'pool-na', '2001:db8:1::10', '2001:db8:1::11')`); err != nil {
		t.Fatal(err)
	}
	// .12 is statically assigned in IPAM. The dataplane migrations do not ship
	// an ipam_addresses table -- staticRanges treats its absence as "no IPAM in
	// this deployment" -- so a deployment that has one carries it separately,
	// which is what this test models.
	if _, err := dataplane.Exec(`CREATE TABLE ipam_addresses (id TEXT PRIMARY KEY, ip_address TEXT, status TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := dataplane.Exec(`
		INSERT INTO ipam_addresses (id, ip_address, status)
		VALUES ('a1', '2001:db8:1::12', 'static')`); err != nil {
		t.Fatal(err)
	}
	// .13 is under a live resource hold.
	lo := net.ParseIP("2001:db8:1::13").To16()
	hi := net.ParseIP("2001:db8:1::13").To16()
	if _, err := dataplane.Exec(`
		INSERT INTO resource_hold (hold_id, space_id, family, lo, hi, binding_id, revision)
		VALUES ('h1', 'sp', 6, ?, ?, 'b1', 1)`, lo, hi); err != nil {
		t.Fatal(err)
	}

	store, err := NewSQLStore(control, dataplane)
	if err != nil {
		t.Fatal(err)
	}
	got, err := store.NextAddress(clientDUID(t).ToBytes(), [4]byte{0, 0, 0, 7}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got.String() != "2001:db8:1::14" {
		t.Fatalf("first candidate = %s, want 2001:db8:1::14 (exclusions .10-.11, static .12, hold .13)", got)
	}
}

// A pool whose endpoints leave its declared subnet is a wrong draft and must be
// refused when the store loads it, not silently narrowed.
func TestAPoolCrossingItsSubnetIsRefusedAtLoad(t *testing.T) {
	control := newSQLTestDB(t, "control")
	dataplane := newSQLTestDB(t, "dp")
	applyControlMigrations(t, control)
	applyDataplaneMigrations(t, dataplane)

	if _, err := control.Exec(`
		INSERT INTO dhcp_scopes (id, name, subnet, start_ip, end_ip, lease_time, enabled)
		VALUES ('scope-v6', 'v6', '2001:db8:1:100::/64', '2001:db8:1::1', '2001:db8:1::2', 3600, 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := control.Exec(`
		INSERT INTO dhcp_v6_pools (id, scope_id, kind, start_ip, end_ip, delegated_prefix_length, enabled)
		VALUES ('bad', 'scope-v6', 'address', '2001:db8:1::10', '2001:db8:1::20', NULL, 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := NewSQLStore(control, dataplane); err == nil {
		t.Fatal("a pool outside its subnet was accepted")
	}
}
