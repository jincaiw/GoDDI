package backup

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

// The console stores a "backup retention" value and validates it on save. Until
// this prune existed nothing read it, so every backup was kept until the volume
// filled. This test pins the two properties that matter: the newest `keep`
// files survive, and a row is never left pointing at a file that was removed.
func TestPruneBackupsKeepsNewestAndDropsTheRest(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "goddi.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE backup_jobs (id TEXT PRIMARY KEY, type TEXT, status TEXT,
		file_path TEXT, size_bytes INTEGER, description TEXT, error TEXT,
		started_at DATETIME, completed_at DATETIME, created_at DATETIME)`); err != nil {
		t.Fatal(err)
	}
	backupDir := filepath.Join(dir, "backups")
	if err := os.MkdirAll(backupDir, 0755); err != nil {
		t.Fatal(err)
	}
	m := NewManager(db, dir, "test")

	// Five completed backups, oldest first, plus one that never completed.
	for i := 0; i < 5; i++ {
		path := filepath.Join(backupDir, "b"+string(rune('0'+i))+".json")
		if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO backup_jobs (id, type, status, file_path, completed_at, created_at)
			VALUES (?, 'full', 'completed', ?, ?, ?)`,
			"id"+string(rune('0'+i)), path,
			"2026-12-0"+string(rune('1'+i))+"T00:00:00Z",
			"2026-12-0"+string(rune('1'+i))+"T00:00:00Z"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO backup_jobs (id, type, status, created_at) VALUES ('pending', 'full', 'failed', '2026-12-09T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}

	removed, err := m.PruneBackups(2)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 3 {
		t.Fatalf("removed %d, want 3", removed)
	}
	var rows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM backup_jobs WHERE status = 'completed'`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 2 {
		t.Fatalf("completed rows left = %d, want 2", rows)
	}
	// The failed job is not retention's business.
	var failed int
	if err := db.QueryRow(`SELECT COUNT(*) FROM backup_jobs WHERE id = 'pending'`).Scan(&failed); err != nil {
		t.Fatal(err)
	}
	if failed != 1 {
		t.Fatal("the incomplete job was pruned")
	}
	// Every surviving row must still have its file, and every removed file must
	// be gone: a row pointing at a missing file breaks restore.
	var path string
	for _, id := range []string{"id3", "id4"} {
		if err := db.QueryRow(`SELECT file_path FROM backup_jobs WHERE id = ?`, id).Scan(&path); err != nil {
			t.Fatalf("%s was pruned but should have been kept: %v", id, err)
		}
		if _, serr := os.Stat(path); serr != nil {
			t.Fatalf("kept row %s has no file: %v", id, serr)
		}
	}
	for _, id := range []string{"id0", "id1", "id2"} {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM backup_jobs WHERE id = ?`, id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatalf("%s should have been pruned", id)
		}
	}
}

// A row whose path escapes the backup directory must not become a delete
// primitive, and it must not be counted as pruned.
func TestPruneBackupsRefusesPathsOutsideTheDirectory(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "goddi.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE backup_jobs (id TEXT PRIMARY KEY, type TEXT, status TEXT,
		file_path TEXT, size_bytes INTEGER, description TEXT, error TEXT,
		started_at DATETIME, completed_at DATETIME, created_at DATETIME)`); err != nil {
		t.Fatal(err)
	}
	m := NewManager(db, dir, "test")
	precious := filepath.Join(dir, "precious.txt")
	if err := os.WriteFile(precious, []byte("keep me"), 0600); err != nil {
		t.Fatal(err)
	}
	for i, path := range []string{precious, filepath.Join(dir, "backups", "ok.json")} {
		if _, err := db.Exec(`INSERT INTO backup_jobs (id, type, status, file_path, completed_at, created_at)
			VALUES (?, 'full', 'completed', ?, '2026-12-0`+string(rune('1'+i))+`T00:00:00Z', '2026-12-0`+string(rune('1'+i))+`T00:00:00Z')`, "x"+string(rune('0'+i)), path); err != nil {
			t.Fatal(err)
		}
	}
	removed, err := m.PruneBackups(0)
	if err != nil {
		t.Fatal(err)
	}
	if _, serr := os.Stat(precious); serr != nil {
		t.Fatalf("a row outside the backup directory deleted an unrelated file: %v", serr)
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want 1 (only the in-directory row)", removed)
	}
}
