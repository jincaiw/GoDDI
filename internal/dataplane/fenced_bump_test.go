package dataplane

import (
	"testing"
)

// H3 from the fifth review: the fenced-address projection only refreshed when the
// DHCP domain's revision moved, and nothing bumped it when ipam_addresses changed —
// so an address fenced in IPAM was handed out until some unrelated scope edit
// bumped the revision. The control-side trigger must bump the revision when a row
// enters or leaves a fenced status.
func TestFencingAnAddressBumpsTheDHCPRevision(t *testing.T) {
	db := newControlDB(t)
	// The address row references a subnet, which references a space.
	if _, err := db.Exec(`INSERT INTO ipam_spaces (id, name) VALUES ('sp1', 'space')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO ipam_subnets (id, space_id, name, cidr) VALUES ('sn1', 'sp1', 'net', '192.0.2.0/24')`); err != nil {
		t.Fatal(err)
	}

	var before int64
	if err := db.QueryRow(`SELECT revision FROM dataplane_revision WHERE domain = 'dhcp'`).Scan(&before); err != nil {
		t.Fatalf("read the dhcp revision: %v", err)
	}

	if _, err := db.Exec(`INSERT INTO ipam_addresses (id, subnet_id, ip_address, status)
		VALUES ('a1', 'sn1', '192.0.2.10', 'gateway')`); err != nil {
		t.Fatalf("insert a fenced address: %v", err)
	}
	var after int64
	if err := db.QueryRow(`SELECT revision FROM dataplane_revision WHERE domain = 'dhcp'`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before+1 {
		t.Fatalf("fencing an address moved the revision %d -> %d, want +1: the projection would stay stale", before, after)
	}

	// Unfencing also counts: the address becomes allocatable again.
	if _, err := db.Exec(`UPDATE ipam_addresses SET status = 'used' WHERE id = 'a1'`); err != nil {
		t.Fatal(err)
	}
	var unfenced int64
	if err := db.QueryRow(`SELECT revision FROM dataplane_revision WHERE domain = 'dhcp'`).Scan(&unfenced); err != nil {
		t.Fatal(err)
	}
	if unfenced != after+1 {
		t.Fatalf("unfencing moved the revision %d -> %d, want +1", after, unfenced)
	}
}

// Ordinary status churn must not bump the revision: the lease plane writes those
// constantly, and a bump per write would make every sync a full re-push.
func TestOrdinaryStatusChurnDoesNotBumpTheRevision(t *testing.T) {
	db := newControlDB(t)
	if _, err := db.Exec(`INSERT INTO ipam_spaces (id, name) VALUES ('sp1', 'space')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO ipam_subnets (id, space_id, name, cidr) VALUES ('sn1', 'sp1', 'net', '192.0.2.0/24')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO ipam_addresses (id, subnet_id, ip_address, status)
		VALUES ('a2', 'sn1', '192.0.2.11', 'used')`); err != nil {
		t.Fatalf("insert an ordinary address: %v", err)
	}
	var before int64
	if err := db.QueryRow(`SELECT revision FROM dataplane_revision WHERE domain = 'dhcp'`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE ipam_addresses SET hostname = 'x' WHERE id = 'a2'`); err != nil {
		t.Fatal(err)
	}
	var after int64
	if err := db.QueryRow(`SELECT revision FROM dataplane_revision WHERE domain = 'dhcp'`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatalf("ordinary churn moved the revision %d -> %d, want no change", before, after)
	}
}
