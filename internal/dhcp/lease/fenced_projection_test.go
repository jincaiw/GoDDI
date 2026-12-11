package lease

import (
	"testing"
)

// M1: an address IPAM has fenced off must not be a candidate.
//
// The allocator's availability query read dhcp_leases and dhcp_reservations and
// nothing else. ipam_addresses lives in the control database and carries the one
// place an operator records that an address is a gateway, excluded, reserved,
// static or in conflict — so an address fenced there but sitting inside a pool
// was handed to a client, and the disagreement was only reported afterwards.
func TestAFencedAddressIsNotAllocated(t *testing.T) {
	db := newAllocDB(t)
	m := NewManager(db)

	// The projection table ships with the dataplane migrations, which this
	// fixture runs. Writing our own DDL here would drift from the real schema --
	// the mistake that hid a missing unique index in an earlier round.
	// The first candidate is fenced: the allocator must skip to the next.
	if _, err := db.Exec(`INSERT INTO ipam_fenced_addresses (ip_address, status) VALUES ('192.0.2.10', 'gateway')`); err != nil {
		t.Fatal(err)
	}

	got, err := m.FindAvailableIP("scope-1")
	if err != nil {
		t.Fatalf("FindAvailableIP: %v", err)
	}
	if got == "192.0.2.10" {
		t.Fatal("the allocator offered an address IPAM marks as a gateway")
	}
	if got != "192.0.2.11" {
		t.Fatalf("allocated %s, want the next address after the fenced one", got)
	}

	// And the fence is visible to the REQUEST path too.
	status, err := m.FencedStatusOf("192.0.2.10")
	if err != nil {
		t.Fatal(err)
	}
	if status != "gateway" {
		t.Fatalf("FencedStatusOf = %q, want gateway", status)
	}
	if s, err := m.FencedStatusOf("192.0.2.11"); err != nil || s != "" {
		t.Fatalf("an ordinary address reported fence %q (err %v)", s, err)
	}
}

// A deployment without the projection — IPAM not linked — must allocate exactly
// as it did before the projection existed, not fail every allocation.
func TestWithoutTheProjectionAllocationIsUnchanged(t *testing.T) {
	db := newAllocDB(t)
	m := NewManager(db)

	got, err := m.FindAvailableIP("scope-1")
	if err != nil {
		t.Fatalf("FindAvailableIP without a projection: %v", err)
	}
	if got != "192.0.2.10" {
		t.Fatalf("allocated %s, want the first address", got)
	}
	if s, err := m.FencedStatusOf("192.0.2.10"); err != nil || s != "" {
		t.Fatalf("FencedStatusOf without a projection = %q (err %v), want empty", s, err)
	}
}
