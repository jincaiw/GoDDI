package reservation

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	goddiassets "github.com/jincaiw/GoDDI"
	"github.com/jincaiw/GoDDI/internal/config"
	"github.com/jincaiw/GoDDI/internal/database"
	_ "modernc.org/sqlite"
)

func identityTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "control.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	// Use the real shipped migrations through a temporary database file so
	// the test always sees the production identity and audit tables.
	dbPath := filepath.Join(t.TempDir(), "migrated.db")
	cfg := config.DatabaseConfig{Driver: "sqlite", DSN: dbPath}
	wrapper, err := database.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wrapper.Close() })
	if err := wrapper.RunMigrationsFS(goddiassets.Migrations()); err != nil {
		t.Fatalf("apply shipped migrations: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for _, stmt := range []string{
		`INSERT INTO dhcp_scopes (id, name, subnet, start_ip, end_ip, lease_time, enabled)
		 VALUES ('s1', 'one', '192.0.2.0/24', '192.0.2.10', '192.0.2.20', 3600, 1),
		        ('s2', 'two', '198.51.100.0/24', '198.51.100.10', '198.51.100.20', 3600, 1)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

// R11-020: a MAC is not a global identity. The same hardware can hold a
// reservation in two different scopes, and each lookup stays inside its scope.
func TestTheSameMACCanBeReservedInTwoScopes(t *testing.T) {
	db := identityTestDB(t)
	m := NewManager(db)
	mac, err := NewIdentity(IdentityMAC, "aa:bb:cc:dd:ee:01")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.CreateScopedReservation("s1", "192.0.2.11", mac, "host1", "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.CreateScopedReservation("s2", "198.51.100.11", mac, "host2", "test"); err != nil {
		t.Fatalf("the same MAC in another scope must be allowed: %v", err)
	}
	one, err := m.GetScopedReservation("s1", mac)
	if err != nil || one == nil || one.IPAddress != "192.0.2.11" {
		t.Fatalf("scope one = %+v, %v", one, err)
	}
	two, err := m.GetScopedReservation("s2", mac)
	if err != nil || two == nil || two.IPAddress != "198.51.100.11" {
		t.Fatalf("scope two = %+v, %v", two, err)
	}
}

// A replay of the same client-id is idempotent: it resolves to the same
// reservation instead of creating a duplicate row.
func TestTheSameClientIDRetransmissionIsIdempotent(t *testing.T) {
	db := identityTestDB(t)
	m := NewManager(db)
	ident, err := NewIdentity(IdentityClientID, "000102030405")
	if err != nil {
		t.Fatal(err)
	}
	first, err := m.CreateScopedReservation("s1", "192.0.2.12", ident, "host", "test")
	if err != nil {
		t.Fatal(err)
	}
	again, err := m.CreateScopedReservation("s1", "192.0.2.12", ident, "host", "test")
	if err != nil {
		t.Fatal(err)
	}
	if first.ID != again.ID {
		t.Fatalf("retransmission created a second reservation: %s then %s", first.ID, again.ID)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM dhcp_reservation_identity`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("identity rows = %d, want 1", n)
	}
}

// Two DUIDs with the same MAC but different IAIDs are different identities.
func TestDifferentIAIDsAreDifferentIdentities(t *testing.T) {
	db := identityTestDB(t)
	m := NewManager(db)
	duid := "0001000112345678001122334455"
	a, err := NewIdentity(IdentityDUIDIANA, duid+"00000001")
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewIdentity(IdentityDUIDIANA, duid+"00000002")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.CreateScopedReservation("s1", "192.0.2.13", a, "a", "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.CreateScopedReservation("s1", "192.0.2.14", b, "b", "test"); err != nil {
		t.Fatal(err)
	}
	got, err := m.GetScopedReservation("s1", b)
	if err != nil || got == nil || got.IPAddress != "192.0.2.14" {
		t.Fatalf("iaid 2 lookup = %+v, %v", got, err)
	}
}

// An identity that already points at one address may not be silently moved to
// another. The refusal is audited rather than just returned.
func TestAnIdentityConflictIsRefusedAndAudited(t *testing.T) {
	db := identityTestDB(t)
	m := NewManager(db)
	ident, err := NewIdentity(IdentityClientID, "deadbeef0001")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.CreateScopedReservation("s1", "192.0.2.15", ident, "host", "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.CreateScopedReservation("s1", "192.0.2.16", ident, "host", "test"); !errors.Is(err, ErrIdentityConflict) {
		t.Fatalf("conflict err = %v, want ErrIdentityConflict", err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM dhcp_identity_conflict_audit
		WHERE scope_id='s1' AND reason='identity_has_another_address'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("conflict audit rows = %d, want 1", n)
	}
}

// An invalid reservation identity is refused before it can resolve anything,
// and the refusal is audited.
func TestAnInvalidIdentityIsRefusedAndAudited(t *testing.T) {
	db := identityTestDB(t)
	m := NewManager(db)
	if _, err := NewIdentity(IdentityDUIDIANA, "00ff"); err == nil {
		t.Fatal("a DUID+IAID key shorter than 5 bytes must be refused")
	}
	if _, err := m.CreateScopedReservation("s1", "192.0.2.17",
		Identity{Type: IdentityDUIDIANA, Key: "00ff"}, "host", "test"); err == nil {
		t.Fatal("an invalid identity was accepted")
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM dhcp_identity_conflict_audit
		WHERE reason='invalid_identity'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("invalid-identity audit rows = %d, want 1", n)
	}
}

// The same MAC with two different client-id options is two clients, not one
// reservation. Falling back to the MAC would give both the same address.
func TestTheSameMACWithDifferentClientIDsResolvesSeparately(t *testing.T) {
	db := identityTestDB(t)
	m := NewManager(db)
	mac, err := NewIdentity(IdentityMAC, "aa:bb:cc:dd:ee:09")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.CreateScopedReservation("s1", "192.0.2.18", mac, "mac-client", "test"); err != nil {
		t.Fatal(err)
	}
	a, err := NewIdentity(IdentityClientID, "aabb0001")
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewIdentity(IdentityClientID, "aabb0002")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.CreateScopedReservation("s1", "192.0.2.19", a, "client-a", "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.CreateScopedReservation("s1", "192.0.2.20", b, "client-b", "test"); err != nil {
		t.Fatal(err)
	}
	gotA, err := m.GetScopedReservation("s1", a)
	if err != nil || gotA == nil || gotA.IPAddress != "192.0.2.19" {
		t.Fatalf("client A = %+v, %v", gotA, err)
	}
	gotB, err := m.GetScopedReservation("s1", b)
	if err != nil || gotB == nil || gotB.IPAddress != "192.0.2.20" {
		t.Fatalf("client B = %+v, %v", gotB, err)
	}
}
