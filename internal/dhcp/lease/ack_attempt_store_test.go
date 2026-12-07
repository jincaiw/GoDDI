package lease

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/jincaiw/GoDDI/internal/dhcp/ackattempt"
)

// A recorded attempt round-trips, and a second attempt for the same lease
// version is refused: a retransmission must not be able to extend a promise by
// writing a later window over the first.
func TestAnAttemptIsRecordedOncePerLeaseVersion(t *testing.T) {
	db := newLeaseStore(t).DB
	store := NewAckAttemptStore(db)

	committed := time.Now().UTC().Truncate(time.Millisecond)
	a, err := ackattempt.New("lease-1", 3, committed, time.Hour, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RecordAttempt(a); err != nil {
		t.Fatal(err)
	}
	got, err := store.Lookup("lease-1", 3)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil {
		t.Fatal("the recorded attempt was not found")
	}
	if got.LeaseVersion != 3 || !got.LatestSend.Equal(a.LatestSend) || !got.SafeReuse.Equal(a.SafeReuse) {
		t.Fatalf("stored attempt = %+v, want %+v", got, a)
	}

	later, err := ackattempt.New("lease-1", 3, committed.Add(time.Minute), time.Hour, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RecordAttempt(later); err == nil {
		t.Fatal("a second attempt for the same lease version overwrote the first")
	}

	// A different version is a new promise and must be accepted.
	next, err := ackattempt.New("lease-1", 4, committed, time.Hour, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RecordAttempt(next); err != nil {
		t.Fatalf("a new lease version must be recordable: %v", err)
	}
}

// A lease version with no attempt means the server never promised anything,
// which is not the same as a promise that expired.
func TestAnAbsentAttemptIsNotAnExpiredOne(t *testing.T) {
	db := newLeaseStore(t).DB
	store := NewAckAttemptStore(db)
	got, err := store.Lookup("never-promised", 1)
	if err != nil {
		t.Fatal(err)
	}
	if got != nil {
		t.Fatalf("lookup = %+v, want nil", got)
	}
	_ = filepath.Join("unused", "placeholder")
}
