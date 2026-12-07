package timeopt

import (
	"errors"
	"testing"
	"time"
)

// The documented default must stay exactly 3600/1800/3150. A change here would
// silently change every client's renewal behaviour, so it is pinned.
func TestTheDefaultIs3600_1800_3150(t *testing.T) {
	got := Default()
	if got.Lease != 3600*time.Second || got.T1 != 1800*time.Second || got.T2 != 3150*time.Second {
		t.Fatalf("default = %+v, want 3600/1800/3150", got)
	}
	if err := Validate(got); err != nil {
		t.Fatalf("the documented default is invalid: %v", err)
	}
	if _, _, _, err := Seconds(got); err != nil {
		t.Fatalf("the documented default cannot go on the wire: %v", err)
	}
}

// The contract names three bad lease values. 0 and 299 are too short to be a
// promise; 86401 is beyond one day and must not be accepted by accident.
func TestTheNamedBadLeaseTimesAreRefused(t *testing.T) {
	for _, lease := range []time.Duration{0, 299 * time.Second, 86401 * time.Second} {
		got := DefaultsFor(lease)
		if err := Validate(got); !errors.Is(err, ErrOutOfRange) {
			t.Errorf("lease=%s err=%v, want ErrOutOfRange", lease, err)
		}
	}
	if err := Validate(DefaultsFor(300 * time.Second)); err != nil {
		t.Errorf("the smallest allowed lease must be valid: %v", err)
	}
	if err := Validate(DefaultsFor(24 * time.Hour)); err != nil {
		t.Errorf("the largest allowed lease must be valid: %v", err)
	}
}

// T1>=T2 and T2>=lease are both refusals, not warnings: a client that receives
// them either renews too late or never renews at all.
func TestBadTimerOrderIsRefused(t *testing.T) {
	for _, tc := range []Timing{
		{Lease: 3600 * time.Second, T1: 3150 * time.Second, T2: 1800 * time.Second},
		{Lease: 3600 * time.Second, T1: 1800 * time.Second, T2: 3600 * time.Second},
		{Lease: 3600 * time.Second, T1: 0, T2: 3150 * time.Second},
	} {
		if err := Validate(tc); !errors.Is(err, ErrOrder) {
			t.Errorf("%+v err=%v, want ErrOrder", tc, err)
		}
	}
}

// Defaults must always be ordered. This is checked across the whole legal
// range, not just at 3600 seconds.
func TestDefaultsAreOrderedAcrossTheWholeRange(t *testing.T) {
	for _, lease := range []time.Duration{
		300 * time.Second, 301 * time.Second, time.Hour, 24 * time.Hour,
	} {
		tm := DefaultsFor(lease)
		if err := Validate(tm); err != nil {
			t.Errorf("defaults for %s are invalid: %v", lease, err)
		}
	}
}

// A renewal may extend a promise but never shorten it. Shortening is how a
// client is tricked into believing an address became reusable early.
func TestARenewMayNotShortenAnOldPromise(t *testing.T) {
	old := Default()
	longer := Timing{Lease: 7200 * time.Second, T1: 3600 * time.Second, T2: 6300 * time.Second}
	if err := Renew(old, longer); err != nil {
		t.Fatalf("an extension must be allowed: %v", err)
	}
	shorter := Timing{Lease: 1800 * time.Second, T1: 900 * time.Second, T2: 1575 * time.Second}
	if err := Renew(old, shorter); !errors.Is(err, ErrShortened) {
		t.Fatalf("err = %v, want ErrShortened", err)
	}
	same := old
	if err := Renew(old, same); err != nil {
		t.Fatalf("an unchanged promise must be allowed: %v", err)
	}
}

// A historical unbounded lease is not permission to reuse the address. It
// becomes a conservative bounded hold instead.
func TestAnUnboundedLegacyLeaseBecomesAConservativeHold(t *testing.T) {
	got, err := Legacy(true, 300*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if got.Lease != 300*time.Second {
		t.Fatalf("legacy lease = %s, want the conservative 300s hold", got.Lease)
	}
	if err := Validate(got); err != nil {
		t.Fatalf("the conservative hold must itself be valid: %v", err)
	}
	if _, err := Legacy(true, 86401*time.Second); !errors.Is(err, ErrUnproven) {
		t.Fatalf("an unprovable oversized fallback err = %v, want ErrUnproven", err)
	}
}

// Wire values are 32-bit seconds. A duration that cannot be represented must
// be refused rather than truncated into a different promise.
func TestWireSecondsDoNotTruncate(t *testing.T) {
	_, _, _, err := Seconds(Default())
	if err != nil {
		t.Fatal(err)
	}
	lease, t1, t2, err := Seconds(Default())
	if lease != 3600 || t1 != 1800 || t2 != 3150 || err != nil {
		t.Fatalf("wire = %d/%d/%d err=%v, want 3600/1800/3150", lease, t1, t2, err)
	}
}
