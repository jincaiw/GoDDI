package server6

import (
	"net"
	"testing"
)

// M3: a client-supplied hint must not land inside an operator exclusion.
//
// takenRanges does not carry a pool's exclusions — v6alloc merges them internally
// when it chooses a candidate — but the hint path bypasses that and only asked
// takenRanges. So a client that named an excluded address was given it, and the
// exclusion the operator wrote was bypassed by simply asking.
func TestAHintInsideAnExclusionIsNotHonoured(t *testing.T) {
	control := newSQLTestDB(t, "control")
	dataplane := newSQLTestDB(t, "dp")
	applyControlMigrations(t, control)
	applyDataplaneMigrations(t, dataplane)
	if _, err := control.Exec(`
		INSERT INTO dhcp_scopes (id, name, subnet, start_ip, end_ip, lease_time, enabled)
		VALUES ('scope-v6', 'v6', '2001:db8:1::/48', '2001:db8:1::1', '2001:db8:1::2', 3600, 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := control.Exec(`
		INSERT INTO dhcp_v6_pools (id, scope_id, kind, start_ip, end_ip, delegated_prefix_length, enabled)
		VALUES ('pool-na', 'scope-v6', 'address', '2001:db8:1::10', '2001:db8:1::20', NULL, 1)`); err != nil {
		t.Fatal(err)
	}
	// .10-.12 excluded by the operator.
	if _, err := control.Exec(`
		INSERT INTO dhcp_v6_pool_exclusions (id, pool_id, start_ip, end_ip)
		VALUES ('ex1', 'pool-na', '2001:db8:1::10', '2001:db8:1::12')`); err != nil {
		t.Fatal(err)
	}
	s, err := NewSQLStore(control, dataplane)
	if err != nil {
		t.Fatal(err)
	}

	// The client asks for an excluded address.
	got, err := s.NextAddress([]byte{0x01}, [4]byte{0, 0, 0, 1}, net.ParseIP("2001:db8:1::11"))
	if err != nil {
		t.Fatalf("NextAddress: %v", err)
	}
	if got != nil && got.String() == "2001:db8:1::11" {
		t.Fatal("an excluded address was handed out because the client asked for it")
	}
	if got == nil {
		t.Fatal("the pool offered nothing although free addresses exist")
	}

	// A hint that is genuinely free is still honoured, so the guard is not
	// refusing every hint.
	free, err := s.NextAddress([]byte{0x02}, [4]byte{0, 0, 0, 2}, net.ParseIP("2001:db8:1::15"))
	if err != nil {
		t.Fatal(err)
	}
	if free == nil || free.String() != "2001:db8:1::15" {
		t.Fatalf("a free hint was not honoured: %v", free)
	}
}
