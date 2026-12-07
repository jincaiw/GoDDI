package system

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/jincaiw/GoDDI/internal/config"
	"github.com/jincaiw/GoDDI/internal/database"
)

func newSettingsDB(t *testing.T) *sql.DB {
	t.Helper()
	dbh, err := database.New(config.DatabaseConfig{
		Driver: "sqlite", DSN: filepath.Join(t.TempDir(), "settings-null.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dbh.Close() })
	if err := dbh.RunMigrations(filepath.Join("..", "..", "migrations")); err != nil {
		t.Fatal(err)
	}
	return dbh.DB
}

// A setting inserted without a description is still a setting. It must not
// disappear from the list, or an operator can neither see nor edit it.
func TestASettingWithoutADescriptionIsListed(t *testing.T) {
	db := newSettingsDB(t)
	if _, err := db.Exec(`INSERT INTO system_settings (key, value) VALUES ('custom_key', 'v')`); err != nil {
		t.Fatal(err)
	}
	m := NewManager(db)
	settings, err := m.ListSettings()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, st := range settings {
		if st.Key == "custom_key" {
			found = true
			if st.Value != "v" || st.Description != "" {
				t.Fatalf("setting = %+v", st)
			}
		}
	}
	if !found {
		t.Fatal("a setting without a description vanished from the list")
	}
}
