package backup

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// audit_logs is append-only by trigger, so retention has to open the documented
// maintenance window rather than delete directly. Two things must hold: old
// rows go, recent rows stay, and the window is closed again even though the
// trigger would otherwise block every future delete.
func TestPruneAuditLogsRemovesOldEntriesAndClosesTheWindow(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "goddi.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, stmt := range []string{
		`CREATE TABLE audit_logs (id TEXT PRIMARY KEY, user_id TEXT, username TEXT, action TEXT,
			resource_type TEXT, resource_id TEXT, detail TEXT, source_ip TEXT, user_agent TEXT,
			success INTEGER, created_at DATETIME)`,
		`CREATE TABLE audit_maintenance (id INTEGER PRIMARY KEY CHECK (id = 1),
			reason TEXT NOT NULL, opened_at DATETIME NOT NULL DEFAULT (datetime('now')))`,
		`CREATE TRIGGER trg_audit_logs_no_delete BEFORE DELETE ON audit_logs
			WHEN NOT EXISTS (SELECT 1 FROM audit_maintenance WHERE id = 1)
			BEGIN SELECT RAISE(ABORT, 'append-only'); END`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().UTC().AddDate(0, 0, -400).Format(time.RFC3339)
	recent := time.Now().UTC().AddDate(0, 0, -1).Format(time.RFC3339)
	for id, at := range map[string]string{"old1": old, "old2": old, "new1": recent} {
		if _, err := db.Exec(`INSERT INTO audit_logs (id, action, created_at) VALUES (?, 'create', ?)`, id, at); err != nil {
			t.Fatal(err)
		}
	}

	// The guard must actually be in force before the prune, or the test would
	// pass on a database where deletion was never restricted.
	if _, err := db.Exec(`DELETE FROM audit_logs WHERE id = 'old1'`); err == nil {
		t.Fatal("audit_logs accepted a delete without the maintenance window")
	}

	removed, err := PruneAuditLogs(db, 30)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 2 {
		t.Fatalf("removed %d, want 2", removed)
	}
	var rows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Fatalf("rows left = %d, want 1", rows)
	}
	var id string
	if err := db.QueryRow(`SELECT id FROM audit_logs`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if id != "new1" {
		t.Fatalf("kept %q, want new1", id)
	}
	// The window must be shut again: the guard has to be back in force.
	var open int
	if err := db.QueryRow(`SELECT COUNT(*) FROM audit_maintenance`).Scan(&open); err != nil {
		t.Fatal(err)
	}
	if open != 0 {
		t.Fatal("the maintenance window was left open")
	}
	if _, err := db.Exec(`DELETE FROM audit_logs WHERE id = 'new1'`); err == nil {
		t.Fatal("the append-only guard was not restored")
	}
}
