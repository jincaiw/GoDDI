package ha

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/jincaiw/GoDDI/internal/config"
)

// MAC-012: a standby stays silent until ownership is actually established, and
// it does not give up when the first attempt is refused.
//
// The auto-failover path already refuses to promote when the peer answered
// inside the quiet window -- that refusal is what "unique ownership proven"
// means here. The existing test only ever returns success from the callback, so
// the refusal-and-retry loop was never exercised: a mirror that stopped after
// one refusal would leave the pair dead, and one that promoted through a
// refusal would serve without ownership. Both are worse than staying silent.
func TestARefusedPromotionKeepsTryingRatherThanGivingUpOrForcing(t *testing.T) {
	dead, _ := net.Listen("tcp", "127.0.0.1:0")
	deadAddr := dead.Addr().String()
	dead.Close()

	c := testConfig(t, config.HARoleStandby)
	c.PeerAddress = deadAddr
	c.PeerAddressBackup = ""
	c.AutoFailover = true
	c.AutoFailoverWindows = 1
	c.PeerStaleAfter = 50 * time.Millisecond
	c.Priority = 5 // the operator marks this node as the one that may promote

	store := openStore(t, "promotion-refusal")
	m, err := NewMirror(c, store)
	if err != nil {
		t.Fatal(err)
	}

	// The peer spoke before it went silent; without that the unknown-priority
	// rule refuses promotion outright, which is a different case.
	m.link.markUp(Watermarks{NodeID: "peer", Role: "primary", Epoch: 1, Priority: 1})

	var mu sync.Mutex
	calls := 0
	// The first attempt is refused, as it is when the peer turns out to have
	// answered inside the quiet window; the second succeeds.
	m.SetAutoPromote(func() bool {
		mu.Lock()
		defer mu.Unlock()
		calls++
		return calls >= 2
	})

	// While no promotion has succeeded the mirror must not be serving: it is a
	// standby, and the whole point of the refusal is that it stays one.
	if state := m.State(); state != StateStandby {
		t.Fatalf("the mirror reports %q before any promotion, want standby", state)
	}
	if m.State().MayBind() {
		t.Fatal("a standby may bind before ownership is established")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = m.Run(ctx)

	mu.Lock()
	got := calls
	mu.Unlock()
	if got < 2 {
		t.Fatalf("the promotion callback ran %d time(s); a refused attempt must be retried, not abandoned", got)
	}
}

// The other half of MAC-012: with auto-failover off -- the default -- a long
// run of failures must never promote. This is the property an operator relies on
// when they have not asked for automatic failover.
func TestWithoutOptInALongOutageNeverPromotes(t *testing.T) {
	dead, _ := net.Listen("tcp", "127.0.0.1:0")
	deadAddr := dead.Addr().String()
	dead.Close()

	c := testConfig(t, config.HARoleStandby)
	c.PeerAddress = deadAddr
	c.PeerAddressBackup = ""
	c.AutoFailover = false // the default
	c.AutoFailoverWindows = 1
	c.PeerStaleAfter = 30 * time.Millisecond

	store := openStore(t, "no-opt-in")
	m, err := NewMirror(c, store)
	if err != nil {
		t.Fatal(err)
	}
	m.link.markUp(Watermarks{NodeID: "peer", Role: "primary", Epoch: 1, Priority: 1})
	promoted := 0
	m.SetAutoPromote(func() bool { promoted++; return true })

	// Long enough for many failure windows to accumulate.
	ctx, cancel := context.WithTimeout(context.Background(), 900*time.Millisecond)
	defer cancel()
	_ = m.Run(ctx)

	if promoted != 0 {
		t.Fatalf("the node promoted itself %d time(s) without auto-failover being enabled", promoted)
	}
}
