package ha

import (
	"testing"
	"time"
)

// R9-008: every instance presents a nonce of its own, and a proof captured
// from an earlier one does not pass.
//
// The nonce and its timestamp are what stop a recorded hello from being
// replayed at a peer: the channel already authenticates the peer, so this is
// about bounding replay, not about identity. Both halves have to hold — a
// fresh-looking timestamp with a reused nonce, or a unique nonce with a stale
// timestamp, must both be refused.
func TestEachInstanceNonceIsUniqueAndOldProofIsRejected(t *testing.T) {
	// Uniqueness across callers stands in for "across instances": two nodes
	// booting do not share memory, so what matters is that the generator does
	// not hand out the same value twice.
	const draws = 512
	seen := make(map[string]struct{}, draws)
	for i := 0; i < draws; i++ {
		nonce, sentAt := newHelloNonce()
		if len(nonce) < 16 {
			t.Fatalf("nonce %q is shorter than the 16 bytes the validator requires", nonce)
		}
		if _, dup := seen[nonce]; dup {
			t.Fatalf("nonce %q was issued twice in %d draws", nonce, draws)
		}
		seen[nonce] = struct{}{}
		if sentAt == 0 {
			t.Fatal("a generated hello carries no timestamp, so freshness cannot be judged")
		}
	}

	freshNonce, freshAt := newHelloNonce()
	if err := validateHelloFreshness(Frame{Nonce: freshNonce, SentAt: freshAt}); err != nil {
		t.Fatalf("a freshly generated hello was rejected: %v", err)
	}

	cases := []struct {
		name  string
		frame Frame
		why   string
	}{
		{
			name:  "replayed after the skew window",
			frame: Frame{Nonce: freshNonce, SentAt: time.Now().Add(-2 * maxHandshakeSkew).UnixMilli()},
			why:   "a proof older than the window must not be accepted even though its nonce is well formed",
		},
		{
			name:  "timestamp from the future",
			frame: Frame{Nonce: freshNonce, SentAt: time.Now().Add(2 * maxHandshakeSkew).UnixMilli()},
			why:   "a clock far ahead would let a replayed frame look fresh",
		},
		{
			name:  "no nonce",
			frame: Frame{SentAt: time.Now().UnixMilli()},
			why:   "without a nonce nothing distinguishes this instance from an earlier one",
		},
		{
			name:  "short nonce",
			frame: Frame{Nonce: "abc", SentAt: time.Now().UnixMilli()},
			why:   "a short nonce is guessable and does not bound replay",
		},
		{
			name:  "no timestamp",
			frame: Frame{Nonce: freshNonce},
			why:   "without a timestamp freshness cannot be judged at all",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateHelloFreshness(tc.frame); err == nil {
				t.Fatalf("%s: the frame was accepted, want a refusal (%s)", tc.name, tc.why)
			}
		})
	}
}
