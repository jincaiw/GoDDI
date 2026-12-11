package ha

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jincaiw/GoDDI/internal/config"
)

// ORB-016, and the part of R9-014 the fencing cannot cover: in a symmetric
// partition both standbys see a dead peer, so both believe they are entitled to
// promote. Priority is the tie-break that decides which one acts, and it has to
// be enforced rather than logged -- a log line does not stop a lower-priority
// node from serving.
//
// The promotion attempts are counted through a real Mirror driving a real dead
// peer address, because the gate being tested sits in Run, not in Takeover.
func TestAutoPromotionRespectsThePriorityTieBreak(t *testing.T) {
	dead, _ := net.Listen("tcp", "127.0.0.1:0")
	deadAddr := dead.Addr().String()
	dead.Close()

	run := func(t *testing.T, priority int, peerPriority int, announce bool) int {
		t.Helper()
		c := testConfig(t, config.HARoleStandby)
		c.PeerAddress = deadAddr
		c.PeerAddressBackup = ""
		c.AutoFailover = true
		c.AutoFailoverWindows = 1
		c.Priority = priority
		c.PeerStaleAfter = 30 * time.Millisecond
		store := openStore(t, "prio")
		m, err := NewMirror(c, store)
		if err != nil {
			t.Fatal(err)
		}
		// The peer's priority is learned from its hello. Feeding it here stands
		// in for a peer that said its number before the link died.
		if announce {
			m.link.markUp(Watermarks{NodeID: "peer", Role: "primary", Priority: peerPriority, Epoch: 1})
		}
		var calls atomic.Int64
		m.SetAutoPromote(func() bool { calls.Add(1); return true })
		ctx, cancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
		defer cancel()
		_ = m.Run(ctx)
		return int(calls.Load())
	}

	t.Run("lower than the peer never promotes", func(t *testing.T) {
		if got := run(t, 2, 5, true); got != 0 {
			t.Fatalf("a node whose priority (2) is below the peer's (5) attempted promotion %d time(s)", got)
		}
	})
	t.Run("higher than the peer promotes", func(t *testing.T) {
		if got := run(t, 9, 5, true); got == 0 {
			t.Fatal("the higher-priority node never attempted its promotion")
		}
	})
	t.Run("zero priority never promotes even with the peer gone", func(t *testing.T) {
		if got := run(t, 0, 0, true); got != 0 {
			t.Fatalf("an unmarked node attempted promotion %d time(s)", got)
		}
	})
	t.Run("a one-sided priority still promotes once the peer has spoken", func(t *testing.T) {
		// The operator marked only the standby (priority 5) and left the
		// primary unset (announced 0). "Higher wins" means this node promotes:
		// reading the announced 0 as "never announced" would disable
		// auto-failover on this pair forever, silently.
		if got := run(t, 5, 0, true); got == 0 {
			t.Fatal("a marked node could not promote when the peer announced 0")
		}
	})

	t.Run("a peer that never announced a priority blocks promotion", func(t *testing.T) {
		// Two standbys that have never reached each other are in identical
		// positions. If both promoted, the pair would have two authors, so the
		// unknown case fails closed and the operator promotes explicitly.
		if got := run(t, 5, 0, false); got != 0 {
			t.Fatalf("a node promoted without knowing the peer's priority (%d attempt(s))", got)
		}
	})
}
