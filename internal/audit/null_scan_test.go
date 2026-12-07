package audit

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/jincaiw/GoDDI/internal/config"
	"github.com/jincaiw/GoDDI/internal/database"
)

func newAuditDB(t *testing.T) *sql.DB {
	t.Helper()
	dbh, err := database.New(config.DatabaseConfig{
		Driver: "sqlite", DSN: filepath.Join(t.TempDir(), "audit-null.db"),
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

// A failed login from a client with no user agent, or one recorded without a
// reason, is ordinary. Reading the login history must not fail the whole page.
func TestLoginHistoryWithNullableFieldsIsReadable(t *testing.T) {
	db := newAuditDB(t)
	if _, err := db.Exec(`
		INSERT INTO login_history (id, user_id, username, auth_type, source_ip, user_agent, success, reason)
		VALUES ('l1', NULL, 'alice', 'password', NULL, NULL, 0, NULL)`); err != nil {
		t.Fatal(err)
	}
	am := NewAuditManager(db)
	rows, total, err := am.QueryLoginHistory("", 1, 20)
	if err != nil {
		t.Fatalf("reading login history with NULL fields failed: %v", err)
	}
	if total != 1 || len(rows) != 1 {
		t.Fatalf("total=%d rows=%d, want 1 each", total, len(rows))
	}
}
