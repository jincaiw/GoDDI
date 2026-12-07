package zone

import (
	"path/filepath"
	"testing"

	"github.com/jincaiw/GoDDI/internal/config"
	"github.com/jincaiw/GoDDI/internal/dataplane"
)

// R6-002: an empty non-terminal exists. The zone publishes x.a.b.example. and
// nothing at a.b.example., so a query for a.b.example. must be NODATA, never
// NXDOMAIN -- NXDOMAIN would let a resolver cache "this branch does not exist"
// and then refuse every name below it.
func TestAnEmptyNonTerminalIsNotNXDOMAIN(t *testing.T) {
	store, err := dataplane.Open(config.DataPlaneZone, filepath.Join(t.TempDir(), "zones.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	zoneStore := NewStore(store.DB)
	defer zoneStore.Close()
	zoneStore.Load()
	zoneManager := NewZoneManager(store.DB, zoneStore)
	z, err := zoneManager.CreateZone(ZoneOptions{Name: "example.test", Type: string(ZoneTypePrimary)})
	if err != nil {
		t.Fatal(err)
	}
	manager := NewRecordManager(store.DB, zoneStore, zoneManager)
	if _, err := manager.CreateRecord(z.ID, RecordOptions{
		Name: "x.a.b", Type: "A", Value: "192.0.2.10",
	}); err != nil {
		t.Fatalf("create record: %v", err)
	}
	zoneStore.Load()

	for _, name := range []string{
		"a.b.example.test.", "b.example.test.", "example.test.",
	} {
		if !zoneStore.NameExists("example.test.", name) {
			t.Errorf("%s was reported as non-existent; it is an empty non-terminal", name)
		}
	}
	// A name with no descendant at all still does not exist.
	if zoneStore.NameExists("example.test.", "deep.nothing.example.test.") {
		t.Error("a name with no descendant was reported as existing")
	}
	if zoneStore.NameExists("example.test.", "other.test.") {
		t.Error("a name outside the zone was reported as existing")
	}
}
