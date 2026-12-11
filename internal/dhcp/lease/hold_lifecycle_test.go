package lease

import (
	"net"
	"testing"
	"time"
)

// H6, first half: a renewal must extend the binding's hold, not insert a second
// one. The row already exists from activation, so the primary key and the overlap
// trigger both abort — and every renewal in a deployment where the scope's subnet
// has an IPAM projection would fail with no acknowledgement at all.
func TestRenewalExtendsTheHoldInsteadOfFailing(t *testing.T) {
	db := newHoldDB(t)
	store := NewHoldStore(db)
	ip := net.ParseIP("192.0.2.20")
	firstEnd := time.Now().UTC().Add(time.Hour).Truncate(time.Second)

	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Acquire(tx, "space-1", "binding-9", ip, firstEnd); err != nil {
		t.Fatalf("acquire: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// The renewal pushes the promise later.
	laterEnd := firstEnd.Add(time.Hour)
	tx2, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Extend(tx2, "binding-9", laterEnd); err != nil {
		t.Fatalf("extending an existing hold failed, so every renewal would fail: %v", err)
	}
	if err := tx2.Commit(); err != nil {
		t.Fatal(err)
	}

	h, err := store.Lookup("binding-9")
	if err != nil {
		t.Fatal(err)
	}
	if h == nil {
		t.Fatal("the hold disappeared")
	}
	if h.SafeReuseMs == nil || *h.SafeReuseMs != laterEnd.UnixMilli() {
		t.Fatalf("safe reuse = %v, want %d", h.SafeReuseMs, laterEnd.UnixMilli())
	}
	if h.Revision < 2 {
		t.Fatalf("revision = %d, want the update to have advanced it", h.Revision)
	}

	// A renewal with an earlier moment must not shorten the promise: the trigger
	// refuses that, and the hold keeps the later moment.
	tx3, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Extend(tx3, "binding-9", firstEnd); err != nil {
		// Refusing is acceptable; silently shortening is not.
		t.Logf("extending backwards was refused, which is the safe outcome: %v", err)
	}
	tx3.Rollback()
	h2, err := store.Lookup("binding-9")
	if err != nil {
		t.Fatal(err)
	}
	if h2.SafeReuseMs == nil || *h2.SafeReuseMs < laterEnd.UnixMilli() {
		t.Fatalf("a backward renewal shortened the promise to %v", h2.SafeReuseMs)
	}
}

// H6, second half: releasing a lease must drop its hold, or the overlap trigger
// refuses every future lease on that address and one released lease makes the
// address unallocatable for good.
func TestReleasingAHoldFreesTheAddressForAFutureBinding(t *testing.T) {
	db := newHoldDB(t)
	store := NewHoldStore(db)
	ip := net.ParseIP("192.0.2.30")
	end := time.Now().UTC().Add(-time.Minute) // already past: safe to reuse

	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	h, err := store.Acquire(tx, "space-1", "binding-old", ip, end)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// Without the release, a new binding on the same address is refused.
	tx2, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Acquire(tx2, "space-1", "binding-new", ip, time.Now().UTC().Add(time.Hour)); err == nil {
		t.Fatal("an overlapping hold was accepted, so the trigger is not doing its job")
	}
	tx2.Rollback()

	// After the release the address is claimable again.
	tx3, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Release(tx3, h.HoldID, ReasonTrustedExpiry, nil, end); err != nil {
		t.Fatalf("release: %v", err)
	}
	if err := tx3.Commit(); err != nil {
		t.Fatal(err)
	}
	tx4, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Acquire(tx4, "space-1", "binding-new", ip, time.Now().UTC().Add(time.Hour)); err != nil {
		t.Fatalf("a released hold left the address unallocatable: %v", err)
	}
	if err := tx4.Commit(); err != nil {
		t.Fatal(err)
	}
}
