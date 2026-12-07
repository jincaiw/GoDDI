package rbac

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/jincaiw/GoDDI/internal/config"
	"github.com/jincaiw/GoDDI/internal/database"
)

func newRBACDB(t *testing.T) *sql.DB {
	t.Helper()
	dbh, err := database.New(config.DatabaseConfig{
		Driver: "sqlite", DSN: filepath.Join(t.TempDir(), "rbac-null.db"),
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

// A permission with no description is ordinary. Reading it must not fail the
// whole permission query, which would deny every request the user makes.
func TestAPermissionWithoutADescriptionIsReadable(t *testing.T) {
	db := newRBACDB(t)
	if _, err := db.Exec(`INSERT INTO users (id, username, password_hash) VALUES ('u1','alice','h')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO roles (id, name) VALUES ('r1','reader')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO permissions (id, resource, action, description)
		VALUES ('p1','dns','read',NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO role_permissions (role_id, permission_id) VALUES ('r1','p1')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO user_roles (user_id, role_id) VALUES ('u1','r1')`); err != nil {
		t.Fatal(err)
	}
	// A group role too, so the second query in the function runs as well.
	if _, err := db.Exec(`INSERT INTO groups (id, name) VALUES ('g1','operators')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO group_roles (group_id, role_id) VALUES ('g1','r1')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO user_groups (user_id, group_id) VALUES ('u1','g1')`); err != nil {
		t.Fatal(err)
	}

	rm := NewRBACManager(db)
	perms, err := rm.GetUserPermissions("u1")
	if err != nil {
		t.Fatalf("reading permissions with a NULL description failed: %v", err)
	}
	found := false
	for _, perm := range perms {
		if perm.Resource == "dns" && perm.Action == "read" {
			found = true
			if perm.Description != "" {
				t.Fatalf("description = %q, want the empty string for a NULL column", perm.Description)
			}
		}
	}
	if !found {
		t.Fatalf("dns:read missing from %+v", perms)
	}
}
