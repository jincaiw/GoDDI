package dataplane

import (
	"database/sql"
	"testing"

	"github.com/pressly/goose/v3"
)

// M3 from the fifth review: the unique index 028 adds would fail to create on a
// deployment that already contains two held rows for one address — the very race
// the index closes — and the DHCP process would then refuse to start after an
// upgrade. The migration removes the older duplicate first.
func TestUpgradeToleratesDuplicateHeldBindingRows(t *testing.T) {
	db, err := sql.Open("sqlite", t.TempDir()+"/dirty.db")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })

	// A database at the state before 028: the table exists, is empty, and the
	// two racing rows are about to be written.
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	goose.SetBaseFS(Migrations())
	defer goose.SetBaseFS(nil)
	if err := goose.UpTo(db, ".", 27); err != nil {
		t.Fatalf("apply migrations up to 027: %v", err)
	}
	insert := `INSERT INTO dhcp_v6_bindings
		(id, scope_id, address, prefix_len, duid, iaid, ia_kind,
		 lease_start, valid_end, preferred_end, status, generation)
		VALUES (?, 'v6', '2001:db8:1::10', 128, ?, 1, 'na', ?, ?, ?, 'active', ?)`
	if _, err := db.Exec(insert, "old", "01", "2026-01-01T00:00:00Z", "2026-01-01T01:00:00Z", "2026-01-01T01:00:00Z", 1); err != nil {
		t.Fatalf("insert the older duplicate: %v", err)
	}
	if _, err := db.Exec(insert, "new", "02", "2026-01-01T00:00:01Z", "2026-01-01T01:00:01Z", "2026-01-01T01:00:01Z", 2); err != nil {
		t.Fatalf("insert the newer duplicate: %v", err)
	}

	// The rest of the migrations, including 028, must now apply cleanly.
	if err := goose.Up(db, "."); err != nil {
		t.Fatalf("upgrading a database with duplicate held rows failed: %v", err)
	}

	// The newer row survives; the older duplicate is gone; the address is held
	// exactly once.
	rows, err := db.Query(`SELECT id FROM dhcp_v6_bindings WHERE address = '2001:db8:1::10'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if len(ids) != 1 || ids[0] != "new" {
		t.Fatalf("after the repair the address is held by %v, want exactly [new]", ids)
	}
}
