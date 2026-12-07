package ackattempt

import (
	"errors"
	"testing"
	"time"
)

var committed = time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)

const (
	lease  = time.Hour
	margin = 2 * time.Second
)

func TestTheReuseWindowCoversTheWholePromise(t *testing.T) {
	a, err := New("lease-1", 1, committed, lease, margin)
	if err != nil {
		t.Fatal(err)
	}
	// safe_reuse must be at least one lease plus the margin beyond the last
	// possible send, or a second client could take an address the first still
	// believes it owns.
	span := a.SafeReuse.Sub(a.LatestSend)
	if span < lease+margin {
		t.Fatalf("window = %s, want at least %s", span, lease+margin)
	}
	if err := a.Validate(); err != nil {
		t.Fatalf("a constructed attempt failed its own rule: %v", err)
	}
}

// A late ACK is worse than silence: it tells a client it owns an address the
// server may already be giving away.
func TestNoAckGoesOutPastTheSendBound(t *testing.T) {
	a, err := New("lease-1", 1, committed, lease, margin)
	if err != nil {
		t.Fatal(err)
	}
	if !a.MaySend(committed) {
		t.Fatal("an ACK immediately after commit must be sendable")
	}
	if a.MaySend(a.LatestSend.Add(time.Millisecond)) {
		t.Fatal("an ACK went out past the send bound")
	}
}

// The commitment stays committed after a missed send: the address is not free
// until the whole promise has elapsed.
func TestTheAddressIsNotReusableAfterAMissedSend(t *testing.T) {
	a, err := New("lease-1", 1, committed, lease, margin)
	if err != nil {
		t.Fatal(err)
	}
	if a.MayReuse(a.LatestSend.Add(time.Minute)) {
		t.Fatal("the address became reusable while the promise was still running")
	}
	if !a.MayReuse(a.SafeReuse.Add(time.Millisecond)) {
		t.Fatal("the address never became reusable after the promise elapsed")
	}
}

// A retransmission past the bound may not re-send the old duration.
func TestARetransmissionPastTheBoundMayNotResendTheOldDuration(t *testing.T) {
	a, err := New("lease-1", 1, committed, lease, margin)
	if err != nil {
		t.Fatal(err)
	}
	ok, reason := a.Retransmit(committed)
	if !ok || reason == "" {
		t.Fatalf("inside the window the retransmission must be allowed: %v %q", ok, reason)
	}
	ok, reason = a.Retransmit(a.LatestSend.Add(time.Second))
	if ok {
		t.Fatal("a retransmission past the bound re-sent the old duration")
	}
	if reason == "" {
		t.Fatal("a refusal must say why")
	}
}

// An unbounded historical duration has no safe reuse time, so it cannot be
// turned into an attempt at all.
func TestAnUnboundedLeaseCannotBecomeAnAttempt(t *testing.T) {
	for _, d := range []time.Duration{0, -time.Second, 4294967295 * time.Second} {
		if _, err := New("lease-1", 1, committed, d, margin); !errors.Is(err, ErrInvalidLease) {
			t.Errorf("duration %s err = %v, want ErrInvalidLease", d, err)
		}
	}
	if _, err := New("", 1, committed, lease, margin); !errors.Is(err, ErrInvalidLease) {
		t.Errorf("empty lease id err = %v, want ErrInvalidLease", err)
	}
	if _, err := New("lease-1", 0, committed, lease, margin); !errors.Is(err, ErrInvalidLease) {
		t.Errorf("version 0 err = %v, want ErrInvalidLease", err)
	}
}

// A window shorter than the promise it covers must be refused, not accepted
// and silently shortened.
func TestATooShortWindowIsRefused(t *testing.T) {
	a := Attempt{
		LeaseID: "lease-1", LeaseVersion: 1,
		LatestSend: committed, LeaseDuration: lease, NetworkMargin: margin,
		SafeReuse: committed.Add(time.Minute), // far too early
	}
	if err := a.Validate(); !errors.Is(err, ErrWindowTooShort) {
		t.Fatalf("err = %v, want ErrWindowTooShort", err)
	}
}
