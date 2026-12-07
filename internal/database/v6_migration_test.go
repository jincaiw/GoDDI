package database_test

import (
	"database/sql"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	goddiassets "github.com/jincaiw/GoDDI"
	"github.com/jincaiw/GoDDI/internal/dataplane"
	_ "modernc.org/sqlite"
)

// The hold tables are a real part of the shipped schema now, not just a
// reference POC. These tests run the actual migration against a file-backed
// database and then try the operations the contract forbids, so a migration
// that creates the tables but drops a guard fails here.
func openMigratedDataplane(t *testing.T) *sql.DB {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "dataplane.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for _, pragma := range []string{
		`PRAGMA journal_mode=WAL`, `PRAGMA synchronous=FULL`,
		`PRAGMA foreign_keys=ON`, `PRAGMA recursive_triggers=ON`,
	} {
		if _, err := db.Exec(pragma); err != nil {
			t.Fatalf("%s: %v", pragma, err)
		}
	}

	// Use the same embedded filesystem the dataplane store uses in production.
	// Reading the SQL files directly would miss a migration that was not
	// embedded in the binary.
	fsys := dataplane.Migrations()
	entries, err := fsReadDir(fsys)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range entries {
		body, err := fsReadFile(fsys, name)
		if err != nil {
			t.Fatal(err)
		}
		up := gooseUp(body)
		if up == "" {
			continue
		}
		if _, err := db.Exec(up); err != nil {
			t.Fatalf("apply dataplane migration %s: %v", name, err)
		}
	}
	return db
}

// TestShippedHoldRejectsOverlap checks the production migration's overlap
// trigger with two IPv6 prefix claims that intersect.
func TestShippedHoldRejectsOverlap(t *testing.T) {
	db := openMigratedDataplane(t)
	lo := make([]byte, 16)
	hi := make([]byte, 16)
	hi[15] = 0xff
	if _, err := db.Exec(`
		INSERT INTO resource_hold (hold_id, space_id, family, lo, hi, binding_id, revision)
		VALUES ('h1', 'sp1', 6, ?, ?, 'b1', 1)`, lo, hi); err != nil {
		t.Fatalf("insert first hold: %v", err)
	}
	_, err := db.Exec(`
		INSERT INTO resource_hold (hold_id, space_id, family, lo, hi, binding_id, revision)
		VALUES ('h2', 'sp1', 6, ?, ?, 'b2', 1)`, lo, hi)
	if err == nil || !strings.Contains(err.Error(), "RESOURCE_OVERLAP") {
		t.Fatalf("overlapping hold err = %v, want RESOURCE_OVERLAP", err)
	}
}

// TestShippedHoldCannotBeReleasedWithoutProof is the authority boundary: a
// hold is a promise, and no process may make an address reusable just by
// deleting its row.
func TestShippedHoldCannotBeReleasedWithoutProof(t *testing.T) {
	db := openMigratedDataplane(t)
	lo := make([]byte, 16)
	hi := make([]byte, 16)
	hi[15] = 0xff
	if _, err := db.Exec(`
		INSERT INTO resource_hold (hold_id, space_id, family, lo, hi, binding_id, safe_reuse_ms, revision)
		VALUES ('h1', 'sp1', 6, ?, ?, 'b1', 1000, 1)`, lo, hi); err != nil {
		t.Fatalf("insert hold: %v", err)
	}
	if _, err := db.Exec(`DELETE FROM resource_hold WHERE hold_id = 'h1'`); err == nil ||
		!strings.Contains(err.Error(), "UNPROVEN_RELEASE") {
		t.Fatalf("unproven release err = %v, want UNPROVEN_RELEASE", err)
	}
}

// A released hold id may never be reused, or an old proof could release a new
// binding that happens to get the same id.
func TestShippedHoldIdIsNeverReused(t *testing.T) {
	db := openMigratedDataplane(t)
	lo := make([]byte, 16)
	hi := make([]byte, 16)
	hi[15] = 0xff
	if _, err := db.Exec(`
		INSERT INTO resource_hold (hold_id, space_id, family, lo, hi, binding_id, revision)
		VALUES ('retired', 'sp1', 6, ?, ?, 'b1', 1)`, lo, hi); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		INSERT INTO hold_release_audit
			(hold_id, revision, reason, evidence_hash, verified_at_ms)
		VALUES ('retired', 1, 'independent_verified_evidence', ?, 0)`,
		make([]byte, 32)); err != nil {
		t.Fatalf("release proof: %v", err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM resource_hold WHERE hold_id = 'retired'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("hold rows after proven release = %d, want 0", n)
	}
	if _, err := db.Exec(`
		INSERT INTO resource_hold (hold_id, space_id, family, lo, hi, binding_id, revision)
		VALUES ('retired', 'sp1', 6, ?, ?, 'b2', 1)`, lo, hi); err == nil ||
		!strings.Contains(err.Error(), "RETIRED_HOLD_ID") {
		t.Fatalf("reused hold id err = %v, want RETIRED_HOLD_ID", err)
	}
}

// The v6 bindings are a separate table, so the v4 lease table and the HA peer
// protocol that copies every one of its columns are untouched.
func TestShippedDataplaneMigrationKeepsV4AndAddsV6Bindings(t *testing.T) {
	db := openMigratedDataplane(t)
	if _, err := db.Exec(`
		INSERT INTO dhcp_leases (id, scope_id, ip_address, mac_address, hostname,
			lease_start, lease_end, status, last_seen, generation)
		VALUES ('v4', 'sc1', '192.0.2.10', '02:00:00:00:00:01', 'host',
			datetime('now'), datetime('now','+1 hour'), 'active', datetime('now'), 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		INSERT INTO dhcp_v6_bindings
			(id, scope_id, address, prefix_len, duid, iaid, ia_kind,
			 lease_start, valid_end, preferred_end, status, generation)
		VALUES ('v6', 'sc1', '2001:db8:1::10', 128, '00:01:02:03', 42, 'na',
			datetime('now'), datetime('now','+1 hour'), datetime('now','+30 minutes'), 'active', 1)`); err != nil {
		t.Fatalf("insert v6 binding: %v", err)
	}
	var v4Host, v6DUID string
	if err := db.QueryRow(`SELECT hostname FROM dhcp_leases WHERE id = 'v4'`).Scan(&v4Host); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT duid FROM dhcp_v6_bindings WHERE id = 'v6'`).Scan(&v6DUID); err != nil {
		t.Fatal(err)
	}
	if v4Host != "host" || v6DUID != "00:01:02:03" {
		t.Fatalf("v4 hostname=%q v6 duid=%q", v4Host, v6DUID)
	}
}

// goose directives are already parsed by the migration guard tests; here we
// need only the Up half of each embedded file to reproduce the shipped schema.
func gooseUp(body string) string {
	const up = "-- +goose Up"
	const down = "-- +goose Down"
	i := strings.Index(body, up)
	if i < 0 {
		return ""
	}
	rest := body[i+len(up):]
	if j := strings.Index(rest, down); j >= 0 {
		rest = rest[:j]
	}
	return rest
}

func fsReadDir(fsys fs.FS) ([]string, error) {
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out, nil
}

func fsReadFile(fsys fs.FS, name string) (string, error) {
	b, err := fs.ReadFile(fsys, name)
	return string(b), err
}

// A scope has to own more than one pool: the IA_NA and IA_PD resources are
// different kinds and both have to exist at once. 041's (scope_id, revision)
// index made the second insert replace the first; 042 must have fixed it.
func TestShippedSchemaAllowsTwoPoolsInOneScope(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "control.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	applyControlMigrationsForTest(t, db)

	if _, err := db.Exec(`
		INSERT INTO dhcp_scopes (id, name, subnet, start_ip, end_ip, lease_time, enabled)
		VALUES ('scope-v6', 'v6', '2001:db8:1::/48', '2001:db8:1::1', '2001:db8:1::2', 3600, 1)`); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`INSERT INTO dhcp_v6_pools (id, scope_id, kind, start_ip, end_ip, delegated_prefix_length, enabled)
		 VALUES ('na', 'scope-v6', 'address', '2001:db8:1::10', '2001:db8:1::20', NULL, 1)`,
		`INSERT INTO dhcp_v6_pools (id, scope_id, kind, start_ip, end_ip, delegated_prefix_length, enabled)
		 VALUES ('pd', 'scope-v6', 'prefix_delegation', '2001:db8:1:100::', '2001:db8:1:200::', 56, 1)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("insert pool: %v", err)
		}
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM dhcp_v6_pools WHERE scope_id = 'scope-v6'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("pools in scope = %d, want 2", n)
	}
}

func applyControlMigrationsForTest(t *testing.T, db *sql.DB) {
	t.Helper()
	fsys := goddiassets.Migrations()
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		body, err := fs.ReadFile(fsys, e.Name())
		if err != nil {
			t.Fatal(err)
		}
		up := gooseUp(string(body))
		if up == "" {
			continue
		}
		if _, err := db.Exec(up); err != nil {
			t.Fatalf("apply control migration %s: %v", e.Name(), err)
		}
	}
}
