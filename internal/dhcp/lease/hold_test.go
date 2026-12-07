package lease

import (
	"database/sql"
	"errors"
	"net"
	"testing"
	"time"
)

// The hold model must be exercised against the real DDL: its triggers are what
// refuse an overlapping hold and an unproven release, and a test that built its
// own table would prove nothing about production.
func newHoldDB(t *testing.T) *sql.DB {
	t.Helper()
	db := newLeaseStore(t).DB
	return db
}

func TestAHoldIsWrittenAndBlocksAOverlap(t *testing.T) {
	db := newHoldDB(t)
	store := NewHoldStore(db)
	ip := net.ParseIP("192.0.2.10")

	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	h, err := store.Acquire(tx, "space-1", "binding-1", ip, time.Now().UTC().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	got, err := store.Lookup("binding-1")
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.HoldID != h.HoldID || got.Family != 4 {
		t.Fatalf("lookup = %+v, want the written hold", got)
	}

	overlaps, err := store.Overlaps("space-1", ip)
	if err != nil {
		t.Fatal(err)
	}
	if !overlaps {
		t.Fatal("a held address was not reported as overlapping")
	}
	// A different address in the same space is unaffected.
	other, err := store.Overlaps("space-1", net.ParseIP("192.0.2.11"))
	if err != nil {
		t.Fatal(err)
	}
	if other {
		t.Fatal("an unheld address reported an overlap")
	}
}

// A second hold over the same range must be refused by the DDL trigger: two
// clients may not both be promised one address.
func TestAnOverlappingHoldIsRefused(t *testing.T) {
	db := newHoldDB(t)
	store := NewHoldStore(db)
	ip := net.ParseIP("192.0.2.20")

	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Acquire(tx, "space-1", "binding-a", ip, time.Now().UTC().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	tx2, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Acquire(tx2, "space-1", "binding-b", ip, time.Now().UTC().Add(time.Hour)); err == nil {
		t.Fatal("a second hold over the same address was accepted")
	}
	_ = tx2.Rollback()
}

// A hold may only be given up on evidence: either the safe-reuse time has
// passed, or somebody verified independently that the address is free.
func TestAReleaseNeedsEvidence(t *testing.T) {
	db := newHoldDB(t)
	store := NewHoldStore(db)
	ip := net.ParseIP("192.0.2.30")
	safeReuse := time.Now().UTC().Add(time.Hour)

	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	h, err := store.Acquire(tx, "space-1", "binding-c", ip, safeReuse)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// Too early: the promise is still running.
	tx2, _ := db.Begin()
	if err := store.Release(tx2, h.HoldID, ReasonTrustedExpiry, []byte("early"), time.Now().UTC()); !errors.Is(err, ErrHoldReleaseUnproven) {
		t.Fatalf("early release err = %v, want ErrHoldReleaseUnproven", err)
	}
	_ = tx2.Rollback()

	// An unknown reason is refused rather than treated as expiry.
	tx3, _ := db.Begin()
	if err := store.Release(tx3, h.HoldID, "because", []byte("x"), time.Now().UTC()); !errors.Is(err, ErrHoldReleaseUnproven) {
		t.Fatalf("unknown reason err = %v, want ErrHoldReleaseUnproven", err)
	}
	_ = tx3.Rollback()

	// Independent evidence is accepted even before the safe-reuse time.
	tx4, _ := db.Begin()
	if err := store.Release(tx4, h.HoldID, ReasonIndependentVerifiedEvidence, []byte("probe proof"), time.Now().UTC()); err != nil {
		t.Fatalf("independent evidence must release: %v", err)
	}
	if err := tx4.Commit(); err != nil {
		t.Fatal(err)
	}
	gone, err := store.Lookup("binding-c")
	if err != nil {
		t.Fatal(err)
	}
	if gone != nil {
		t.Fatal("the hold survived its release")
	}

	// Trusted expiry works once the window has passed.
	tx5, _ := db.Begin()
	h2, err := store.Acquire(tx5, "space-1", "binding-d", net.ParseIP("192.0.2.31"), time.Now().UTC().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if err := tx5.Commit(); err != nil {
		t.Fatal(err)
	}
	tx6, _ := db.Begin()
	if err := store.Release(tx6, h2.HoldID, ReasonTrustedExpiry, []byte("expired"), time.Now().UTC()); err != nil {
		t.Fatalf("a release after the safe-reuse time must succeed: %v", err)
	}
	if err := tx6.Commit(); err != nil {
		t.Fatal(err)
	}
}

// A confirmed binding must write its hold without the caller having to ask:
// that is what makes the hold authoritative rather than advisory.
func TestAConfirmedBindingWritesItsHold(t *testing.T) {
	db := newLeaseStore(t).DB
	seedScope(t, db, "scope-hold", "lan", "192.0.2.0/24", "192.0.2.10", "192.0.2.20")
	// The data-plane store carries an IPAM subnet projection. SpaceFor joins
	// the scope to it, so the test seeds one whose CIDR matches the scope.
	if _, err := db.Exec(`
		INSERT OR IGNORE INTO ipam_subnets (id, space_id, cidr)
		VALUES ('subnet-hold', 'space-hold', '192.0.2.0/24')`); err != nil {
		t.Fatal(err)
	}

	m := NewManager(db)
	store := NewHoldStore(db)
	m.SetHoldStore(store)

	offered, err := m.ReserveAddress("scope-hold", "192.0.2.12", "aa:bb:cc:dd:ee:12", "host12")
	if err != nil {
		t.Fatal(err)
	}
	if h, err := store.Lookup(offered.ID); err != nil {
		t.Fatal(err)
	} else if h != nil {
		t.Fatal("an offer already wrote a hold; only a confirmed binding may")
	}

	activated, err := m.ActivateLease(offered.ID, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	h, err := store.Lookup(activated.ID)
	if err != nil {
		t.Fatal(err)
	}
	if h == nil {
		t.Fatal("a confirmed binding wrote no hold")
	}
	if h.SpaceID != "space-hold" || h.Family != 4 {
		t.Fatalf("hold = %+v, want the binding's space and family 4", h)
	}
	overlaps, err := store.Overlaps("space-hold", net.ParseIP("192.0.2.12"))
	if err != nil {
		t.Fatal(err)
	}
	if !overlaps {
		t.Fatal("the confirmed address is not fenced by its hold")
	}
}
