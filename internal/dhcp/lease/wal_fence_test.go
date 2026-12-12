package lease

import (
	"context"
	"path/filepath"
	"testing"
)

// The event-sourced store is a supported configuration (lease_store: wal). Its
// FencedStatusOf used to return "" unconditionally, which made the IPAM fence
// silently absent for every deployment that chose it — the same defect the
// projection was added to fix, reintroduced on one of the two stores.
func TestTheWALStoreAnswersTheFenceQuery(t *testing.T) {
	db := newLeaseStore(t).DB
	store, err := OpenWALLeaseStore(context.Background(), WALLeaseStoreConfig{
		Path:     filepath.Join(t.TempDir(), "leases.wal"),
		DB:       db,
		Capacity: 8,
	})
	if err != nil {
		t.Fatalf("open the WAL store: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO ipam_fenced_addresses (ip_address, status) VALUES ('192.0.2.77', 'excluded')`); err != nil {
		t.Fatalf("insert fence: %v", err)
	}

	status, err := store.FencedStatusOf("192.0.2.77")
	if err != nil {
		t.Fatal(err)
	}
	if status != "excluded" {
		t.Fatalf("the WAL store reported fence %q, want excluded", status)
	}
	// An ordinary address is not fenced.
	if s, err := store.FencedStatusOf("192.0.2.78"); err != nil || s != "" {
		t.Fatalf("an ordinary address reported fence %q (err %v)", s, err)
	}
}

// H4 from the fifth review: the WAL store answered the fence query but its
// allocator never consulted the projection. The in-memory index works from pools
// loaded at open, and those pools carried only operator reservations — so
// DISCOVER offered a fenced address and REQUEST then NAKed it. The exclusion the
// operator wrote did not take effect at all.
func TestTheWALAllocatorSkipsAFencedAddress(t *testing.T) {
	db := newLeaseStore(t).DB
	seedScope(t, db, "scope-1", "lan", "192.0.2.0/24", "192.0.2.10", "192.0.2.12")
	if _, err := db.Exec(`INSERT INTO ipam_fenced_addresses (ip_address, status) VALUES ('192.0.2.10', 'excluded')`); err != nil {
		t.Fatalf("insert fence: %v", err)
	}

	store, err := OpenWALLeaseStore(context.Background(), WALLeaseStoreConfig{
		Path:     filepath.Join(t.TempDir(), "leases.wal"),
		DB:       db,
		Capacity: 8,
	})
	if err != nil {
		t.Fatalf("open the WAL store: %v", err)
	}

	got, err := store.FindAvailableIP("scope-1")
	if err != nil {
		t.Fatalf("FindAvailableIP: %v", err)
	}
	if got == "192.0.2.10" {
		t.Fatal("the WAL allocator offered an address IPAM has fenced off")
	}
	if got != "192.0.2.11" {
		t.Fatalf("allocated %q, want the next address after the fenced one", got)
	}
}
