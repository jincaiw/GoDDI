// Package ackattempt bounds when a DHCP ACK may still be sent.
//
// The server commits a lease and only then puts a datagram on the wire. It
// cannot know whether that datagram arrived, so the promise it made has to
// cover every moment a send could still be in flight. Two times matter:
//
//   - latest_send_ms: after this, no ACK for this promise may go out. Sending
//     later would tell a client it owns an address the server may already have
//     begun to give away.
//   - safe_reuse_ms: before this, the address may not be handed to anybody
//     else. It is the last possible send plus one full lease plus a margin for
//     the network, because a client that received a late ACK still treats the
//     address as its own for the whole lease.
//
// An attempt is durable before the send, never after: a crash between the two
// must leave the commitment standing.
package ackattempt

import (
	"errors"
	"fmt"
	"time"
)

// Errors are refusals rather than warnings.
var (
	ErrWindowTooShort = errors.New("ack attempt window is shorter than the promise it covers")
	ErrInvalidLease   = errors.New("invalid lease duration")
	ErrExpired        = errors.New("ack attempt window has expired")
)

// MaxLeaseSeconds is the largest duration a single ACK may promise. The
// historical 0xffffffff is excluded: it means unbounded, not "a very long
// lease", and an unbounded promise has no safe reuse time at all.
const MaxLeaseSeconds = 4294967294

// Attempt is one durable commitment to send an ACK.
type Attempt struct {
	LeaseID       string
	LeaseVersion  int64
	LatestSend    time.Time
	LeaseDuration time.Duration
	NetworkMargin time.Duration
	SafeReuse     time.Time
}

// New builds an attempt and enforces the window rule.
func New(leaseID string, leaseVersion int64, committedAt time.Time, leaseDuration, networkMargin time.Duration) (Attempt, error) {
	if leaseID == "" {
		return Attempt{}, fmt.Errorf("%w: empty lease id", ErrInvalidLease)
	}
	if leaseVersion < 1 {
		return Attempt{}, fmt.Errorf("%w: lease version %d", ErrInvalidLease, leaseVersion)
	}
	secs := int64(leaseDuration / time.Second)
	if secs < 1 || secs > MaxLeaseSeconds {
		return Attempt{}, fmt.Errorf("%w: %s", ErrInvalidLease, leaseDuration)
	}
	if networkMargin < 0 {
		return Attempt{}, fmt.Errorf("%w: negative network margin", ErrWindowTooShort)
	}

	// The send window is the gap between the commit and the moment a reply is
	// no longer useful to the client. It is deliberately short: a client that
	// has not heard back retries, and a late ACK is worse than silence.
	latest := committedAt.Add(networkMargin)
	safe := latest.Add(leaseDuration).Add(networkMargin)
	a := Attempt{
		LeaseID:       leaseID,
		LeaseVersion:  leaseVersion,
		LatestSend:    latest,
		LeaseDuration: leaseDuration,
		NetworkMargin: networkMargin,
		SafeReuse:     safe,
	}
	if err := a.Validate(); err != nil {
		return Attempt{}, err
	}
	return a, nil
}

// Validate enforces the contract inequality.
func (a Attempt) Validate() error {
	span := a.SafeReuse.Sub(a.LatestSend)
	need := a.LeaseDuration + a.NetworkMargin
	if span < need {
		return fmt.Errorf("%w: window %s < lease %s + margin %s",
			ErrWindowTooShort, span, a.LeaseDuration, a.NetworkMargin)
	}
	return nil
}

// MaySend reports whether an ACK for this attempt may still go out. Past the
// bound the answer is silence: the client retries, and the commitment stays
// committed so the address is not handed to anybody else in the meantime.
func (a Attempt) MaySend(now time.Time) bool { return !now.After(a.LatestSend) }

// MayReuse reports whether the address may be offered to another client.
func (a Attempt) MayReuse(now time.Time) bool { return !now.Before(a.SafeReuse) }

// Retransmit decides what a retransmitted REQUEST for the same lease version
// may do. Re-sending the original duration past the bound would extend a
// promise the server can no longer keep track of, so the only safe answers are
// a fresh durable promise (a new lease version) or silence.
func (a Attempt) Retransmit(now time.Time) (resend bool, reason string) {
	if a.MaySend(now) {
		return true, "within the original send window"
	}
	return false, "past the original send bound: a new durable promise or silence"
}
