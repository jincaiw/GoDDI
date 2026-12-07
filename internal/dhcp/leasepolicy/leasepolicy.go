// Package leasepolicy decides whether a lease commitment may be reclaimed.
//
// The hard case is a historical 0xffffffff lease: it was written by an older
// system to mean "unbounded", not "a very long time from now". Treating it as
// an ordinary numeric expiry lets a sweeper reclaim an address the holder was
// told it could keep indefinitely. The same rule applies to an unreadable or
// absent expiry: an unknown range is isolated until somebody proves a release.
package leasepolicy

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// ReclaimDecision is the answer the expiry sweeper must obey.
type ReclaimDecision string

const (
	ReclaimAllowed   ReclaimDecision = "allowed"
	ReclaimForbidden ReclaimDecision = "forbidden"
)

// ErrInvalidLeaseTime means a stored expiry cannot be interpreted as a bounded
// promise. It is a refusal, not a reason to guess.
var ErrInvalidLeaseTime = errors.New("invalid lease expiry")

// InfiniteSentinel is the historical value used for unbounded leases.
const InfiniteSentinel = 0xffffffff

// Decide reports whether an expiry may be reclaimed at now.
func Decide(expiry string, now time.Time) (ReclaimDecision, error) {
	trimmed := strings.TrimSpace(expiry)
	if trimmed == "" {
		return ReclaimForbidden, fmt.Errorf("%w: missing expiry", ErrInvalidLeaseTime)
	}
	// The sentinel appears in three spellings across historical rows: hex with
	// and without a prefix, and the decimal value. All three mean unbounded.
	if strings.EqualFold(trimmed, "0xffffffff") ||
		strings.EqualFold(trimmed, fmt.Sprintf("0x%08x", uint32(InfiniteSentinel))) ||
		trimmed == fmt.Sprint(uint32(InfiniteSentinel)) {
		return ReclaimForbidden, nil
	}
	end, err := time.Parse("2006-01-02T15:04:05Z", trimmed)
	if err != nil {
		return ReclaimForbidden, fmt.Errorf("%w: %q", ErrInvalidLeaseTime, expiry)
	}
	if now.Before(end) {
		return ReclaimForbidden, nil
	}
	return ReclaimAllowed, nil
}

// SecondsSentinel reports whether a numeric DHCP lease-time option is the
// historical unbounded value. A 32-bit max is never a normal short lease.
func SecondsSentinel(v uint32) bool { return v == InfiniteSentinel }
