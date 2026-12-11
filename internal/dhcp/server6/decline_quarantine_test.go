package server6

import (
	"testing"
	"time"
)

// M4: a DECLINE is not a RELEASE.
//
// A DECLINE says the client found the address already in use. Treating it as a
// release freed the address immediately, so the next solicit was offered the same
// address again — the decline loop the v4 path fixed with a quarantine. The
// binding must leave the candidate pool instead.
func TestADeclinedAddressLeavesTheCandidatePool(t *testing.T) {
	control := newSQLTestDB(t, "control")
	dataplane := newSQLTestDB(t, "dp")
	applyControlMigrations(t, control)
	applyDataplaneMigrations(t, dataplane)

	if _, err := control.Exec(`
		INSERT INTO dhcp_scopes (id, name, subnet, start_ip, end_ip, lease_time, enabled)
		VALUES ('scope-v6', 'v6', '2001:db8:1::/48', '2001:db8:1::1', '2001:db8:1::2', 3600, 1)`); err != nil {
		t.Fatal(err)
	}
	// A single-address pool, so the difference between "freed" and "quarantined"
	// is unambiguous: with one candidate there is nowhere else to go.
	if _, err := control.Exec(`
		INSERT INTO dhcp_v6_pools (id, scope_id, kind, start_ip, end_ip, delegated_prefix_length, enabled)
		VALUES ('pool-na', 'scope-v6', 'address', '2001:db8:1::10', '2001:db8:1::10', NULL, 1)`); err != nil {
		t.Fatal(err)
	}
	s, err := NewSQLStore(control, dataplane)
	if err != nil {
		t.Fatalf("NewSQLStore: %v", err)
	}

	duid := []byte{0x01, 0x02, 0x03}
	iaid := [4]byte{0, 0, 0, 1}

	addr, err := s.NextAddress(duid, iaid, nil)
	if err != nil {
		t.Fatal(err)
	}
	if addr == nil {
		t.Fatal("the pool offered nothing")
	}
	if err := s.Commit(Binding{
		Address: addr, PrefixLen: 128, DUID: duid, IAID: iaid, Kind: "na",
		Valid: time.Hour, Preferred: time.Hour,
	}); err != nil {
		t.Fatalf("commit: %v", err)
	}

	// The client declines it.
	if err := s.Decline(duid, iaid, "na"); err != nil {
		t.Fatalf("decline: %v", err)
	}

	// The address must not be offered again — to this client or another.
	if again, err := s.NextAddress(duid, iaid, nil); err != nil {
		t.Fatal(err)
	} else if again != nil {
		t.Fatalf("a declined address was offered again: %s", again)
	}
	other := []byte{0x04, 0x05, 0x06}
	if again, err := s.NextAddress(other, iaid, nil); err != nil {
		t.Fatal(err)
	} else if again != nil {
		t.Fatalf("a declined address was offered to another client: %s", again)
	}

	// The row records why, so an operator can see it.
	var status string
	if err := dataplane.QueryRow(`SELECT status FROM dhcp_v6_bindings LIMIT 1`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "conflict" {
		t.Fatalf("declined binding status = %q, want conflict", status)
	}
}

// The control: a RELEASE does free the address, so the two paths are genuinely
// different rather than both refusing.
func TestAReleasedAddressReturnsToThePool(t *testing.T) {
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
		VALUES ('pool-na', 'scope-v6', 'address', '2001:db8:1::10', '2001:db8:1::10', NULL, 1)`); err != nil {
		t.Fatal(err)
	}
	s, err := NewSQLStore(control, dataplane)
	if err != nil {
		t.Fatal(err)
	}
	duid := []byte{0x01}
	iaid := [4]byte{0, 0, 0, 1}
	addr, err := s.NextAddress(duid, iaid, nil)
	if err != nil || addr == nil {
		t.Fatalf("no address: %v", err)
	}
	if err := s.Commit(Binding{Address: addr, PrefixLen: 128, DUID: duid, IAID: iaid, Kind: "na",
		Valid: time.Hour, Preferred: time.Hour}); err != nil {
		t.Fatal(err)
	}
	if err := s.Release(duid, iaid, "na"); err != nil {
		t.Fatal(err)
	}
	again, err := s.NextAddress([]byte{0x09}, iaid, nil)
	if err != nil {
		t.Fatal(err)
	}
	if again == nil {
		t.Fatal("a released address did not return to the pool")
	}
}
