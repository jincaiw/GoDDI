package lease

import (
	"sync"
	"testing"
)

// H3: the WAL store's CreateLease checks "is this address held by somebody else"
// and then admits, and those two steps are not one critical section. With the
// server's concurrent request workers, two callers could both pass the check and
// both be acknowledged the same address. The SQLite path is protected by a
// partial unique index on (scope_id, ip_address); the in-memory path needs the
// same constraint evaluated under the lock that applies the write.
//
// This drives the index directly, which is where the constraint now lives, so the
// race window is exercised rather than reasoned about.
func TestTheIndexRefusesTwoHeldLeasesOnOneAddress(t *testing.T) {
	idx := NewMemoryIndex()
	idx.SetPools([]AddressPool{{ScopeID: "scope-1", StartIP: "10.30.0.10", EndIP: "10.30.0.20"}})

	first := Lease{
		ID: "lease-a", ScopeID: "scope-1", IPAddress: "10.30.0.11",
		MACAddress: "aa:bb:cc:dd:ee:01", Status: LeaseStatusActive, Generation: 1,
	}
	if err := idx.UpsertChecked(first); err != nil {
		t.Fatalf("first binding: %v", err)
	}

	// A different client, same address: refused.
	second := first
	second.ID = "lease-b"
	second.MACAddress = "aa:bb:cc:dd:ee:02"
	if err := idx.UpsertChecked(second); err == nil {
		t.Fatal("a second client was given an address another client already holds")
	}

	// The holder itself may update its own row (renewal, generation bump).
	renewed := first
	renewed.Generation = 2
	if err := idx.UpsertChecked(renewed); err != nil {
		t.Fatalf("the holder could not update its own binding: %v", err)
	}

	// The index still names the original holder.
	held, ok := idx.HeldByIP("10.30.0.11")
	if !ok || held.MACAddress != "aa:bb:cc:dd:ee:01" {
		t.Fatalf("the address is held by %v, want the original client", held)
	}
}

// The same race, driven concurrently: of N callers claiming one address, exactly
// one may end up holding it.
func TestOnlyOneOfManyConcurrentBindingsWinsAnAddress(t *testing.T) {
	idx := NewMemoryIndex()
	idx.SetPools([]AddressPool{{ScopeID: "scope-1", StartIP: "10.30.0.10", EndIP: "10.30.0.20"}})

	const workers = 16
	var wg sync.WaitGroup
	var mu sync.Mutex
	won := 0
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			l := Lease{
				ID: "lease-" + string(rune('a'+i)), ScopeID: "scope-1", IPAddress: "10.30.0.12",
				MACAddress: "aa:bb:cc:dd:ee:" + string(rune('0'+i)), Status: LeaseStatusActive, Generation: 1,
			}
			if err := idx.UpsertChecked(l); err == nil {
				mu.Lock()
				won++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if won != 1 {
		t.Fatalf("%d callers were allowed to hold one address, want exactly 1", won)
	}
}
