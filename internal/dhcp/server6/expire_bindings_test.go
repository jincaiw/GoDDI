package server6

import (
	"testing"
	"time"
)

// M5: v6 bindings never expired.
//
// Nothing ever moved a binding past its valid lifetime, so bindingRanges kept the
// address out of the candidate pool for ever and the pool leaked one address per
// lease. The v4 store has ExpireLeases for exactly this; this is its v6
// counterpart.
func TestAnExpiredBindingReturnsItsAddressToThePool(t *testing.T) {
	control := newSQLTestDB(t, "control")
	dataplane := newSQLTestDB(t, "dp")
	applyControlMigrations(t, control)
	applyDataplaneMigrations(t, dataplane)
	if _, err := control.Exec(`
		INSERT INTO dhcp_scopes (id, name, subnet, start_ip, end_ip, lease_time, enabled)
		VALUES ('scope-v6', 'v6', '2001:db8:1::/48', '2001:db8:1::1', '2001:db8:1::2', 3600, 1)`); err != nil {
		t.Fatal(err)
	}
	// One address, so "did it come back" has no ambiguity.
	if _, err := control.Exec(`
		INSERT INTO dhcp_v6_pools (id, scope_id, kind, start_ip, end_ip, delegated_prefix_length, enabled)
		VALUES ('pool-na', 'scope-v6', 'address', '2001:db8:1::10', '2001:db8:1::10', NULL, 1)`); err != nil {
		t.Fatal(err)
	}
	s, err := NewSQLStore(control, dataplane)
	if err != nil {
		t.Fatal(err)
	}

	duid := []byte{0x01, 0x02}
	iaid := [4]byte{0, 0, 0, 1}
	addr, err := s.NextAddress(duid, iaid, nil)
	if err != nil || addr == nil {
		t.Fatalf("no address: %v", err)
	}
	if err := s.Commit(Binding{Address: addr, PrefixLen: 128, DUID: duid, IAID: iaid, Kind: "na",
		Valid: time.Hour, Preferred: time.Hour}); err != nil {
		t.Fatal(err)
	}

	// While the lease is live the address is taken.
	if again, err := s.NextAddress([]byte{0x09}, iaid, nil); err != nil {
		t.Fatal(err)
	} else if again != nil {
		t.Fatal("a live binding's address was offered to another client")
	}

	// Age it past its valid lifetime.
	if _, err := dataplane.Exec(`UPDATE dhcp_v6_bindings SET valid_end = datetime('now', '-1 hour')`); err != nil {
		t.Fatal(err)
	}
	// Nothing sweeps on its own; the sweep must find it.
	n, err := s.ExpireBindings()
	if err != nil {
		t.Fatalf("ExpireBindings: %v", err)
	}
	if n != 1 {
		t.Fatalf("expired %d bindings, want 1", n)
	}
	if again, err := s.NextAddress([]byte{0x09}, iaid, nil); err != nil {
		t.Fatal(err)
	} else if again == nil {
		t.Fatal("an expired binding's address never returned to the pool: the pool leaks one address per lease")
	}
}

// A quarantine whose horizon has not passed survives the sweep; one whose
// horizon has passed is released like any expired lease. (This test originally
// asserted that a quarantined row is never swept at all, which is the premise the
// fifth review falsified: without a horizon a declined address left its pool for
// ever.)
func TestTheSweepRespectsAQuarantinesHorizon(t *testing.T) {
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
	// The quarantine stands: its horizon is an hour away.
	if _, err := dataplane.Exec(`
		INSERT INTO dhcp_v6_bindings
			(id, scope_id, address, prefix_len, duid, iaid, ia_kind,
			 lease_start, valid_end, preferred_end, status, generation)
		VALUES ('d1', 'v6', '2001:db8:1::10', 128, '01', 1, 'na',
			datetime('now'), datetime('now','+1 hour'), datetime('now','+1 hour'), 'conflict', 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ExpireBindings(); err != nil {
		t.Fatal(err)
	}
	var status string
	if err := dataplane.QueryRow(`SELECT status FROM dhcp_v6_bindings WHERE id='d1'`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "conflict" {
		t.Fatalf("a live quarantine became %q; the sweep must respect its horizon", status)
	}

	// The horizon passes: the sweep releases it, as v4 does for an expired lease.
	if _, err := dataplane.Exec(`UPDATE dhcp_v6_bindings SET valid_end = datetime('now','-1 minute')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ExpireBindings(); err != nil {
		t.Fatal(err)
	}
	if err := dataplane.QueryRow(`SELECT status FROM dhcp_v6_bindings WHERE id='d1'`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "expired" {
		t.Fatalf("an expired quarantine stayed %q; the address would never return to the pool", status)
	}
}
