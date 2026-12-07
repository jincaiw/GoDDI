// Package timeopt validates DHCP time options before a commitment is made.
//
// The contract is deliberately asymmetric: a new promise must be internally
// consistent and bounded, while an old promise may only be extended. A
// shortened lease is how a client is made to believe an address became
// reusable when the server had in fact promised it for longer.
package timeopt

import (
	"errors"
	"fmt"
	"math"
	"time"
)

// Errors returned by Validate and Migration.
var (
	// ErrOutOfRange means the lease itself is not a usable new promise.
	ErrOutOfRange = errors.New("dhcp lease time is out of range")
	// ErrOrder means T1/T2 are not strictly between zero and the lease.
	ErrOrder = errors.New("dhcp time options are not ordered")
	// ErrShortened means a renewal would take time away from an old promise.
	ErrShortened = errors.New("a DHCP promise may not be shortened")
	// ErrUnproven means an expiry cannot be established and must be treated
	// conservatively rather than assumed to have passed.
	ErrUnproven = errors.New("dhcp expiry is unproven")
)

// Default is the contract's default new-commitment timing.
const (
	DefaultLease = 3600 * time.Second
	DefaultT1    = 1800 * time.Second
	DefaultT2    = 3150 * time.Second
)

// MinimumLease is the smallest lease a new commitment may promise. A lease of
// 0 or 299 seconds is not a usable promise; it is a malformed or hostile
// configuration that would churn bindings and DNS records.
const MinimumLease = 300 * time.Second

// MaximumLease bounds a new promise. 86401 seconds is deliberately rejected:
// a promise beyond one day must be an explicit documented decision, not an
// accidental digit.
const MaximumLease = 24 * time.Hour

// Timing is a lease and its two renewal timers.
type Timing struct {
	Lease time.Duration
	T1    time.Duration
	T2    time.Duration
}

// DefaultsFor returns the contract default timers for a valid lease. When the
// operator has not configured T1/T2, T1=floor(lease/2) and
// T2=floor(lease*7/8), which must satisfy 0<T1<T2<lease.
func DefaultsFor(lease time.Duration) Timing {
	if lease <= 0 {
		return Timing{}
	}
	return Timing{Lease: lease, T1: lease / 2, T2: lease * 7 / 8}
}

// Default returns the documented 3600/1800/3150 default.
func Default() Timing { return DefaultsFor(DefaultLease) }

// Validate checks a new commitment.
func Validate(t Timing) error {
	if t.Lease < MinimumLease || t.Lease > MaximumLease {
		return fmt.Errorf("%w: lease=%s, want [%s,%s]",
			ErrOutOfRange, t.Lease, MinimumLease, MaximumLease)
	}
	if t.T1 <= 0 || t.T2 <= 0 || t.T1 >= t.T2 || t.T2 >= t.Lease {
		return fmt.Errorf("%w: lease=%s T1=%s T2=%s (want 0<T1<T2<lease)",
			ErrOrder, t.Lease, t.T1, t.T2)
	}
	return nil
}

// Renew validates an extension of an existing promise. The new lease may be
// longer, but never shorter: shortening is a breach of the earlier promise.
func Renew(old, next Timing) error {
	if err := Validate(next); err != nil {
		return err
	}
	if next.Lease < old.Lease {
		return fmt.Errorf("%w: old=%s next=%s", ErrShortened, old.Lease, next.Lease)
	}
	return nil
}

// Legacy converts a historical "unbounded" entry into a conservative bounded
// commitment. A zero or negative duration in old data does not mean "no
// promise": it means the duration cannot be proven, so the server holds the
// resource conservatively instead of silently making it reusable.
func Legacy(unbounded bool, fallback time.Duration) (Timing, error) {
	if !unbounded {
		if err := Validate(DefaultsFor(fallback)); err != nil {
			return Timing{}, err
		}
		return DefaultsFor(fallback), nil
	}
	// An unprovable old promise gets the shortest defensible hold, never a
	// long lease inferred from an absent field.
	if fallback < MinimumLease || fallback > MaximumLease {
		return Timing{}, fmt.Errorf("%w: fallback=%s", ErrUnproven, fallback)
	}
	return DefaultsFor(fallback), nil
}

// Seconds converts a timing into the wire's 32-bit second values.
func Seconds(t Timing) (uint32, uint32, uint32, error) {
	if err := Validate(t); err != nil {
		return 0, 0, 0, err
	}
	if t.Lease > time.Duration(math.MaxUint32)*time.Second {
		return 0, 0, 0, fmt.Errorf("%w: lease %s exceeds 32-bit seconds", ErrOutOfRange, t.Lease)
	}
	return uint32(t.Lease / time.Second), uint32(t.T1 / time.Second), uint32(t.T2 / time.Second), nil
}
