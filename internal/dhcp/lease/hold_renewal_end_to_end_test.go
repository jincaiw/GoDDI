package lease

import (
	"testing"
	"time"
)

// H6 through the Manager, not just the hold store: with an IPAM projection in
// place (the standard IPAM-to-DHCP flow), a renewal used to call Acquire, which
// INSERTs a row that already exists, so the primary key or the overlap trigger
// aborted and the renewal returned an error. No acknowledgement ever followed.
//
// This drives CreateLease then RenewLease on a scope whose subnet has a
// projection, which is what makes SpaceFor resolve a space and the hold model
// engage at all.
func TestRenewalSucceedsWhenTheScopeHasAnIPAMProjection(t *testing.T) {
	store := newLeaseStore(t)
	db := store.DB
	seedScope(t, db, "scope-1", "lan", "10.40.0.0/24", "10.40.0.10", "10.40.0.20")

	// The projection that makes a hold exist: SpaceFor joins dhcp_scopes.subnet
	// to ipam_subnets.cidr.
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS ipam_subnets (
		id TEXT PRIMARY KEY, space_id TEXT, cidr TEXT, lifecycle_state TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO ipam_subnets (id, space_id, cidr)
		VALUES ('sn1', 'space-1', '10.40.0.0/24')`); err != nil {
		t.Fatal(err)
	}

	m := NewManager(db)
	m.SetHoldStore(NewHoldStore(db))
	if !m.holds.Available() {
		t.Fatal("the hold store reports itself unavailable, so this test would prove nothing")
	}

	created, err := m.CreateLease("scope-1", "10.40.0.11", "aa:bb:cc:dd:ee:01", "host", time.Hour)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := m.holds.Lookup(created.ID); err != nil {
		t.Fatalf("the activation did not write a hold: %v", err)
	}

	// The renewal must succeed, not fail on a duplicate hold.
	renewed, err := m.RenewLease(created.ID, 2*time.Hour)
	if err != nil {
		t.Fatalf("renewal failed in an IPAM-projected deployment, so the client never gets an ACK: %v", err)
	}
	if renewed.Generation <= created.Generation {
		t.Fatalf("renewal generation = %d, want it to advance past %d", renewed.Generation, created.Generation)
	}
	h, err := m.holds.Lookup(created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if h == nil || h.SafeReuseMs == nil {
		t.Fatal("the renewal lost the hold")
	}
	if h.Revision < 2 {
		t.Fatalf("hold revision = %d, want the renewal to have extended it", h.Revision)
	}
}

// H1 from the fifth review: the release proof derived its moment from the lease
// row's second-truncated string, while the hold was written at millisecond
// precision from now+duration. verifiedMs was therefore almost always strictly
// below the stored moment, Release refused the proof, and releaseHoldFor only
// logged a warning — the hold survived the release and the address stayed fenced
// for ever, which is exactly what the release path exists to prevent.
//
// This drives the full cycle: create (hold written), renew (hold extended), then
// release — and asserts the hold is really gone, not just logged as failed.
func TestReleaseAfterRenewalActuallyDropsTheHold(t *testing.T) {
	store := newLeaseStore(t)
	db := store.DB
	seedScope(t, db, "scope-1", "lan", "10.50.0.0/24", "10.50.0.10", "10.50.0.20")
	if _, err := db.Exec(`INSERT INTO ipam_subnets (id, space_id, cidr)
		VALUES ('sn2', 'space-1', '10.50.0.0/24')`); err != nil {
		t.Fatal(err)
	}
	m := NewManager(db)
	m.SetHoldStore(NewHoldStore(db))
	if !m.holds.Available() {
		t.Fatal("hold store unavailable")
	}

	created, err := m.CreateLease("scope-1", "10.50.0.11", "aa:bb:cc:dd:ee:21", "host", 3*time.Hour+731*time.Millisecond)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// Renewal extends the hold with another sub-second moment.
	if _, err := m.RenewLease(created.ID, 2*time.Hour+913*time.Millisecond); err != nil {
		t.Fatalf("renew: %v", err)
	}
	if _, err := m.holds.Lookup(created.ID); err != nil {
		t.Fatal(err)
	}

	// The release must succeed in dropping the hold.
	if err := m.ReleaseLease(created.ID); err != nil {
		t.Fatalf("release: %v", err)
	}
	h, err := m.holds.Lookup(created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if h != nil {
		t.Fatal("the hold survived the release; the address stays fenced for ever")
	}

	// And a new binding on that address is no longer refused.
	again, err := m.CreateLease("scope-1", "10.50.0.11", "aa:bb:cc:dd:ee:22", "other", time.Hour)
	if err != nil {
		t.Fatalf("a released address could not be leased again: %v", err)
	}
	if again == nil {
		t.Fatal("no lease was created")
	}
}
