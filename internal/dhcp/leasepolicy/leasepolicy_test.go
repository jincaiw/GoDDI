package leasepolicy

import (
	"errors"
	"testing"
	"time"
)

var now = time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)

// A historical 0xffffffff lease was written to mean "unbounded". Reading it as
// a timestamp or a large number would let a sweeper reclaim an address the
// holder was told it could keep.
func TestTheInfiniteSentinelIsNeverReclaimed(t *testing.T) {
	for _, value := range []string{"0xffffffff", "0xFFFFFFFF", "4294967295"} {
		got, err := Decide(value, now)
		if err != nil {
			t.Fatalf("%s: unexpected error %v", value, err)
		}
		if got != ReclaimForbidden {
			t.Fatalf("%s => %s, want forbidden", value, got)
		}
	}
}

// An unreadable or absent expiry is not permission to reuse the address: an
// unknown range stays isolated until a release is proven.
func TestAnUnknownExpiryStaysIsolated(t *testing.T) {
	for _, value := range []string{"", "   ", "not-a-time", "2026-13-45T99:99:99Z"} {
		got, err := Decide(value, now)
		if !errors.Is(err, ErrInvalidLeaseTime) {
			t.Errorf("%q err = %v, want ErrInvalidLeaseTime", value, err)
		}
		if got != ReclaimForbidden {
			t.Errorf("%q => %s, want forbidden", value, got)
		}
	}
}

func TestABoundedExpiryIsReclaimedOnlyAfterItPasses(t *testing.T) {
	future := now.Add(time.Hour).Format("2006-01-02T15:04:05Z")
	if got, err := Decide(future, now); err != nil || got != ReclaimForbidden {
		t.Fatalf("future = %s, %v; want forbidden", got, err)
	}
	past := now.Add(-time.Hour).Format("2006-01-02T15:04:05Z")
	if got, err := Decide(past, now); err != nil || got != ReclaimAllowed {
		t.Fatalf("past = %s, %v; want allowed", got, err)
	}
}

func TestTheNumericSentinelIsRecognised(t *testing.T) {
	if !SecondsSentinel(0xffffffff) {
		t.Fatal("0xffffffff was not recognised as the unbounded sentinel")
	}
	if SecondsSentinel(3600) {
		t.Fatal("an ordinary lease was treated as unbounded")
	}
}
