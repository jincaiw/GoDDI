package server6

import (
	"errors"
	"net"
	"testing"
	"time"
)

// H4: the bindings table's only uniqueness was on id, which is DUID+IAID — the
// client's own row. Two clients racing a REQUEST for the same address both read
// the same taken set and both committed, because nothing on the schema side
// disagreed. Migration 028 adds a partial unique index on held addresses, and the
// commit maps that constraint to ErrAddressHeld so the caller can re-allocate.
func TestCommitRefusesASecondHeldBindingOnOneAddress(t *testing.T) {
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
	s, err := NewSQLStore(control, dataplane)
	if err != nil {
		t.Fatalf("NewSQLStore: %v", err)
	}

	first := Binding{
		Address:   net.ParseIP("2001:db8:1::10"),
		PrefixLen: 128,
		DUID:      []byte{0x01, 0x02, 0x03},
		IAID:      [4]byte{0, 0, 0, 1},
		Kind:      "na",
		Valid:     time.Hour, Preferred: 30 * time.Minute,
	}
	if err := s.Commit(first); err != nil {
		t.Fatalf("first commit: %v", err)
	}

	// A different client (different DUID+IAID) commits the same address.
	second := first
	second.DUID = []byte{0x04, 0x05, 0x06}
	second.IAID = [4]byte{0, 0, 0, 2}
	if err := s.Commit(second); !errors.Is(err, ErrAddressHeld) {
		t.Fatalf("a second client committed an address another client holds: %v", err)
	}

	// The holder renewing its own binding is not a conflict: the index row is
	// that client's own.
	if err := s.Commit(first); err != nil {
		t.Fatalf("the holder could not renew its own binding: %v", err)
	}

	// A released row frees the address: the unique index covers only held
	// statuses, so the address becomes claimable again.
	var id string
	if err := dataplane.QueryRow(`SELECT id FROM dhcp_v6_bindings LIMIT 1`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := dataplane.Exec(`UPDATE dhcp_v6_bindings SET status = 'released' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	third := second
	third.IAID = [4]byte{0, 0, 0, 3}
	if err := s.Commit(third); err != nil {
		t.Fatalf("an address freed by a release could not be claimed: %v", err)
	}
}
