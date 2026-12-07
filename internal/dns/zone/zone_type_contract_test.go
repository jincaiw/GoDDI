package zone

import (
	"path/filepath"
	"testing"

	"github.com/jincaiw/GoDDI/internal/config"
	"github.com/jincaiw/GoDDI/internal/dataplane"
)

func newZoneFixture(t *testing.T) (*ZoneManager, *RecordManager, *Store) {
	t.Helper()
	store, err := dataplane.Open(config.DataPlaneZone, filepath.Join(t.TempDir(), "zones.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	zs := NewStore(store.DB)
	t.Cleanup(func() { zs.Close() })
	zm := NewZoneManager(store.DB, zs)
	rm := NewRecordManager(store.DB, zs, zm)
	return zm, rm, zs
}

// R11-012: a zone type whose whole function is to reach another server cannot
// be created without telling it where that server is. Accepting one leaves a
// secondary that can never sync and a stub that answers nothing, and the
// operator only finds out when a name fails to resolve.
func TestASecondaryOrStubZoneRequiresItsPrimary(t *testing.T) {
	zm, _, _ := newZoneFixture(t)

	for _, zt := range []ZoneType{ZoneTypeSecondary, ZoneTypeStub} {
		if _, err := zm.CreateZone(ZoneOptions{Name: "no-upstream.test", Type: string(zt)}); err == nil {
			t.Fatalf("a %s zone was created with no primary address", zt)
		}
		// With one it is accepted.
		if _, err := zm.CreateZone(ZoneOptions{
			Name: "with-upstream-" + string(zt) + ".test", Type: string(zt),
			TransferPolicy: "192.0.2.53:53",
		}); err != nil {
			t.Fatalf("a %s zone with a primary was refused: %v", zt, err)
		}
	}
	// A primary needs no upstream.
	if _, err := zm.CreateZone(ZoneOptions{Name: "primary.test", Type: string(ZoneTypePrimary)}); err != nil {
		t.Fatalf("a primary zone was refused: %v", err)
	}
}

// R11-012: a secondary's records come from its primary and the next refresh
// replaces them, so a local write would report success and then be quietly
// undone. In between, the name would resolve differently here than everywhere
// else.
func TestASecondaryZoneIsReadOnly(t *testing.T) {
	zm, rm, zs := newZoneFixture(t)
	sec, err := zm.CreateZone(ZoneOptions{
		Name: "secondary.test", Type: string(ZoneTypeSecondary),
		TransferPolicy: "192.0.2.53:53",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Seed a record the way a transfer would, so update and delete have
	// something to refuse.
	if _, err := rm.db.Exec(`
		INSERT INTO dns_records (id, zone_id, name, type, value, ttl, enabled, authored_locally)
		VALUES ('sec-1', ?, 'www.secondary.test.', 'A', '192.0.2.10', 300, 1, 0)`, sec.ID); err != nil {
		t.Fatal(err)
	}
	zs.Load()

	if _, err := rm.CreateRecord(sec.ID, RecordOptions{Name: "new", Type: "A", Value: "192.0.2.11"}); err == nil {
		t.Fatal("a record was created in a secondary zone")
	}
	if _, err := rm.UpdateRecord("sec-1", RecordOptions{Value: "192.0.2.99"}); err == nil {
		t.Fatal("a record was updated in a secondary zone")
	}
	if err := rm.DeleteRecord("sec-1"); err == nil {
		t.Fatal("a record was deleted from a secondary zone")
	}
	if _, err := rm.BatchCreateRecords(sec.ID, []RecordOptions{
		{Name: "batch", Type: "A", Value: "192.0.2.12"},
	}); err == nil {
		t.Fatal("a batch was created in a secondary zone")
	}
}

// A primary zone stays writable, so the guard cannot pass by refusing
// everything.
func TestAPrimaryZoneStaysWritable(t *testing.T) {
	zm, rm, _ := newZoneFixture(t)
	z, err := zm.CreateZone(ZoneOptions{Name: "writable.test", Type: string(ZoneTypePrimary)})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := rm.CreateRecord(z.ID, RecordOptions{Name: "www", Type: "A", Value: "192.0.2.10"})
	if err != nil {
		t.Fatalf("a primary zone refused a create: %v", err)
	}
	if _, err := rm.UpdateRecord(rec.ID, RecordOptions{Value: "192.0.2.11"}); err != nil {
		t.Fatalf("a primary zone refused an update: %v", err)
	}
	if err := rm.DeleteRecord(rec.ID); err != nil {
		t.Fatalf("a primary zone refused a delete: %v", err)
	}
}
