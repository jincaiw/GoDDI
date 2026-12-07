package auth

import (
	"crypto/sha256"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/jincaiw/GoDDI/internal/config"
	"github.com/jincaiw/GoDDI/internal/database"
)

func newAuthDB(t *testing.T) *sql.DB {
	t.Helper()
	dbh, err := database.New(config.DatabaseConfig{
		Driver: "sqlite", DSN: filepath.Join(t.TempDir(), "auth-null.db"),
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

// A session with no recorded client address or user agent is ordinary: a
// command-line client sends no UA, and some transports present no address.
// Reading it must not fail the whole lookup.
func TestASessionWithoutIPOrUserAgentIsReadable(t *testing.T) {
	db := newAuthDB(t)
	if _, err := db.Exec(`INSERT INTO users (id, username, password_hash) VALUES ('u1','alice','h')`); err != nil {
		t.Fatal(err)
	}
	raw := "session-token"
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(raw)))
	if _, err := db.Exec(`INSERT INTO sessions (id, user_id, token_hash, ip_address, user_agent, expires_at)
		VALUES ('s1','u1',?,NULL,NULL,datetime('now','+1 hour'))`, hash); err != nil {
		t.Fatal(err)
	}
	sm := NewSessionManager(db)
	s, err := sm.ValidateSession(raw)
	if err != nil {
		t.Fatalf("reading a session with no IP or UA failed: %v", err)
	}
	if s == nil {
		t.Fatal("no session returned")
	}
}
