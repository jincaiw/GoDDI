package audit

import (
	"database/sql"
	"path/filepath"
	"strings"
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

// Each audit entry links to the previous one. Editing a middle row breaks the
// chain, which is what makes tampering detectable rather than just recorded.
func TestAuditHashChain(t *testing.T) {
	db := newAuditDB(t)
	am := NewAuditManager(db)

	for _, action := range []string{"a.one", "a.two", "a.three"} {
		if err := am.Log(LogEntry{
			UserID: "u1", Username: "alice", Action: action,
			ResourceType: "dns", Success: true,
		}); err != nil {
			t.Fatalf("logging %s: %v", action, err)
		}
	}

	rows, err := db.Query(`
		SELECT id, action, entry_hash, prev_hash FROM audit_logs ORDER BY rowid`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var prev string
	var count int
	for rows.Next() {
		var id, action, hash, prevHash string
		if err := rows.Scan(&id, &action, &hash, &prevHash); err != nil {
			t.Fatal(err)
		}
		if prevHash != prev {
			t.Fatalf("%s prev_hash=%q, want %q", action, prevHash, prev)
		}
		if len(hash) != 64 || strings.Trim(hash, "0123456789abcdef") != "" {
			t.Fatalf("%s has an invalid hash %q", action, hash)
		}
		prev = hash
		count++
	}
	if count != 3 {
		t.Fatalf("rows = %d, want 3", count)
	}
}
