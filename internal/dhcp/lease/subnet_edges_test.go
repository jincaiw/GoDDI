package lease

import (
	"strconv"
	"testing"
)

// M2 from the fifth review: the allocator could offer the subnet's network or
// broadcast address, which the REQUEST path then refused. Every new client spent
// an offer on one to get a NAK, and in a pool whose last free address is the
// broadcast the pool looked exhausted.
func TestTheAllocatorNeverOffersSubnetEdges(t *testing.T) {
	db := newAllocDB(t)
	m := NewManager(db)

	// The fixture's scope is 192.0.2.10-192.0.2.12 inside 192.0.2.0/24. Widen it
	// to the subnet edges, the shape an operator-typed range can take.
	if _, err := db.Exec(`UPDATE dhcp_scopes SET start_ip = '192.0.2.0', end_ip = '192.0.2.255' WHERE id = 'scope-1'`); err != nil {
		t.Fatal(err)
	}

	got, err := m.FindAvailableIP("scope-1")
	if err != nil {
		t.Fatalf("FindAvailableIP: %v", err)
	}
	if got == "192.0.2.0" {
		t.Fatal("the allocator offered the subnet's network address")
	}
	if got != "192.0.2.1" {
		t.Fatalf("allocated %s, want the first usable host address", got)
	}

	// Hold everything up to the broadcast: the last free address must not be it.
	if _, err := db.Exec(`UPDATE dhcp_leases SET status = 'released'`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i <= 254; i++ {
		if _, err := db.Exec(`INSERT INTO dhcp_leases (id, scope_id, ip_address, mac_address, hostname,
			client_id, lease_start, lease_end, status, last_seen, generation)
			VALUES (?, 'scope-1', ?, 'aa:bb:cc:dd:ee:ff', 'h', '', datetime('now'), datetime('now','+1 hour'), 'active', datetime('now'), 1)`,
			"hold-"+strconv.Itoa(i), "192.0.2."+strconv.Itoa(i)); err != nil {
			t.Fatalf("hold .%d: %v", i, err)
		}
	}
	if _, err := m.FindAvailableIP("scope-1"); err == nil {
		t.Fatal("the broadcast address was offered as the last candidate; the pool is not actually empty")
	}
}

// A /31 has no network or broadcast address (RFC 3021), so both addresses stay
// usable.
func TestA31SubnetKeepsBothAddresses(t *testing.T) {
	for _, cidr := range []string{"192.0.2.4/31", "192.0.2.4/32", ""} {
		if _, _, ok := subnetEdges(cidr); ok {
			t.Fatalf("subnetEdges(%q) claimed a network/broadcast pair", cidr)
		}
	}
	network, broadcast, ok := subnetEdges("192.0.2.0/24")
	if !ok {
		t.Fatal("subnetEdges(192.0.2.0/24) reported nothing")
	}
	if network != 0xc0000200 || broadcast != 0xc00002ff {
		t.Fatalf("edges = %#x..%#x, want 0xc0000200..0xc00002ff", network, broadcast)
	}
}
