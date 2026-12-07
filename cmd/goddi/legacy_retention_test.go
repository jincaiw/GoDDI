package main

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/jincaiw/GoDDI/internal/backup"
	"github.com/jincaiw/GoDDI/internal/system"
)

func TestApplyRetentionWithStoredBackupPolicy(t *testing.T) {
	for _, tc := range []struct {
		name    string
		policy  string
		wantOld bool
	}{
		{name: "legacy zero", policy: "0", wantOld: true},
		{name: "keep one", policy: "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			db, err := sql.Open("sqlite", filepath.Join(dir, "goddi.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.Exec(`CREATE TABLE system_settings (key TEXT PRIMARY KEY, value TEXT);
				INSERT INTO system_settings VALUES ('log_retention_days', '0');
				CREATE TABLE backup_jobs (id TEXT PRIMARY KEY, status TEXT, file_path TEXT, completed_at TEXT, created_at TEXT);`); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(`INSERT INTO system_settings VALUES ('backup_retention', ?)`, tc.policy); err != nil {
				t.Fatal(err)
			}
			backupDir := filepath.Join(dir, "backups")
			if err := os.Mkdir(backupDir, 0700); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"1", "2"} {
				path := filepath.Join(backupDir, id+".json")
				if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
					t.Fatal(err)
				}
				if _, err := db.Exec(`INSERT INTO backup_jobs VALUES (?, 'completed', ?, ?, ?)`, id, path, id, id); err != nil {
					t.Fatal(err)
				}
			}
			settings := system.NewManager(db)
			defer settings.Close()
			applyRetention(settings, backup.NewManager(db, dir, "test"), db)
			for _, id := range []string{"1", "2"} {
				want := id == "2" || tc.wantOld
				var present bool
				if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM backup_jobs WHERE id=?)`, id).Scan(&present); err != nil {
					t.Fatal(err)
				}
				if present != want {
					t.Errorf("backup %s row present = %t, want %t", id, present, want)
				}
				_, err := os.Stat(filepath.Join(backupDir, id+".json"))
				if (want && err != nil) || (!want && !os.IsNotExist(err)) {
					t.Errorf("backup %s stat error = %v, want present %t", id, err, want)
				}
			}
		})
	}
}
