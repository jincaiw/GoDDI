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

func TestNetworkAtPoolStartDoesNotHideOccupiedHosts(t *testing.T) {
	db := newAllocDB(t)
	if _, err := db.Exec(`UPDATE dhcp_scopes SET start_ip='192.0.2.0', end_ip='192.0.2.3', subnet='192.0.2.0/30' WHERE id='scope-1';
	INSERT INTO dhcp_leases (id, scope_id, ip_address, mac_address, hostname, client_id, lease_start, lease_end, status, last_seen, generation)
	VALUES ('used-1','scope-1','192.0.2.1','02:00:00:00:00:01','one','',datetime('now'),datetime('now','+1 hour'),'active',datetime('now'),1)`); err != nil {
		t.Fatal(err)
	}
	m := NewManager(db)
	if got, err := m.FindAvailableIP("scope-1"); err != nil || got != "192.0.2.2" {
		t.Fatalf("first host is occupied, got %q, %v", got, err)
	}
	if _, err := db.Exec(`INSERT INTO dhcp_reservations (id,scope_id,ip_address,mac_address,hostname,description,enabled)
	VALUES ('used-2','scope-1','192.0.2.2','02:00:00:00:00:02','two','',1)`); err != nil {
		t.Fatal(err)
	}
	if got, err := m.FindAvailableIP("scope-1"); err == nil {
		t.Fatalf("no usable host remains, offered %s", got)
	}
	if usage, err := m.ScopeUtilization(); err != nil || len(usage) != 1 || usage[0].Held != 4 || usage[0].Active != 1 || usage[0].Reserved != 1 {
		t.Fatalf("exhausted pool: %+v, %v", usage, err)
	}
}

func TestPoolExclusionsAgreeAcrossStorageAndCapacity(t *testing.T) {
	store := newLeaseStore(t)
	db := store.DB
	seedScope(t, db, "small", "small", "192.0.2.0/30", "192.0.2.0", "192.0.2.3")
	seedScope(t, db, "p2p", "p2p", "198.51.100.0/31", "198.51.100.0", "198.51.100.1")
	seedScope(t, db, "host", "host", "203.0.113.7/32", "203.0.113.7", "203.0.113.7")
	if _, err := db.Exec(`INSERT INTO ipam_fenced_addresses (ip_address,status)
	VALUES ('192.0.2.0','excluded'), ('192.0.2.1','excluded'), ('203.0.113.80','excluded');
	INSERT INTO dhcp_reservations (id,scope_id,ip_address,mac_address,hostname,description,enabled)
	VALUES ('also-held','small','192.0.2.1','02:00:00:00:00:01','one','',1)`); err != nil {
		t.Fatal(err)
	}
	pools, err := loadAddressPools(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	idx := NewMemoryIndex()
	if err := idx.ReplaceChecked(nil, pools); err != nil {
		t.Fatalf("a fence in a different subnet broke the WAL snapshot: %v", err)
	}
	m := NewManager(db)
	usage, err := m.ScopeUtilization()
	if err != nil || len(usage) != 3 {
		t.Fatalf("scope usage: %+v, %v", usage, err)
	}
	want := map[string]string{"small": "192.0.2.2", "p2p": "198.51.100.0", "host": "203.0.113.7"}
	free := map[string]int{"small": 1, "p2p": 2, "host": 1}
	for _, u := range usage {
		if u.Pool-u.Held != free[u.Scope] {
			t.Errorf("pool exclusions counted incorrectly: %+v", u)
		}
		for mode, find := range map[string]func(string) (string, error){"SQLite": m.FindAvailableIP, "WAL": idx.FindAvailableIP} {
			if got, err := find(u.Scope); err != nil || got != want[u.Scope] {
				t.Errorf("%s scope %s returned %s, %v, want %s", mode, u.Scope, got, err, want[u.Scope])
			}
		}
	}
}
