package lease

import (
	"testing"
	"time"
)

// M7: a repeated DECLINE must extend the quarantine.
//
// The status guard on the conflict update listed only active and offered, so a
// row already in conflict matched zero rows — which the caller reads as a silent
// success. A sustained decline loop therefore re-freed the address as soon as the
// first quarantine expired, and the loop resumed. The WAL store extended it; the
// two stores now agree.
func TestARepeatedDeclineExtendsTheQuarantine(t *testing.T) {
	db := newAllocDB(t)
	m := NewManager(db)

	created, err := m.CreateLease("scope-1", "192.0.2.10", "aa:bb:cc:dd:ee:01", "host", time.Hour)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	first, err := m.QuarantineIP("scope-1", "192.0.2.10", created.MACAddress)
	if err != nil {
		t.Fatalf("first quarantine: %v", err)
	}
	firstEnd, err := time.Parse("2006-01-02T15:04:05Z", first.LeaseEnd)
	if err != nil {
		t.Fatalf("first quarantine end %q: %v", first.LeaseEnd, err)
	}

	// Wait a moment so an extension is distinguishable from the same timestamp.
	time.Sleep(1100 * time.Millisecond)

	second, err := m.QuarantineIP("scope-1", "192.0.2.10", created.MACAddress)
	if err != nil {
		t.Fatalf("repeated quarantine: %v", err)
	}
	secondEnd, err := time.Parse("2006-01-02T15:04:05Z", second.LeaseEnd)
	if err != nil {
		t.Fatalf("second quarantine end %q: %v", second.LeaseEnd, err)
	}
	if !secondEnd.After(firstEnd) {
		t.Fatalf("a repeated decline did not extend the quarantine: %s then %s",
			firstEnd.Format(time.RFC3339), secondEnd.Format(time.RFC3339))
	}
	if second.Status != LeaseStatusConflict {
		t.Fatalf("status after a repeated decline = %s, want conflict", second.Status)
	}

	// And the address is still not a candidate.
	if got, err := m.FindAvailableIP("scope-1"); err != nil {
		t.Fatal(err)
	} else if got == "192.0.2.10" {
		t.Fatal("a quarantined address was offered as a candidate")
	}
}
