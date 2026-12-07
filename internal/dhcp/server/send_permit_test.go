package server

import (
	"errors"
	"net"
	"testing"
	"time"
)

// R6-016: fencing must refuse new permits, revoke the ones already held, and
// only report the drain once every holder has let go.
func TestFencingRefusesNewPermitsAndRevokesOutstandingOnes(t *testing.T) {
	g := NewSendPermitGate()

	held, err := g.Acquire()
	if err != nil {
		t.Fatal(err)
	}
	if held.Revoked() {
		t.Fatal("a fresh permit was already revoked")
	}

	g.Fence()

	// A permit taken before fencing must now be revoked: the socket has to
	// drain rather than emit a packet from a node that lost authority.
	if !held.Revoked() {
		t.Fatal("an outstanding permit survived fencing")
	}
	// New permits are refused outright.
	if _, err := g.Acquire(); !errors.Is(err, ErrSendPermitFenced) {
		t.Fatalf("post-fence acquire err = %v, want ErrSendPermitFenced", err)
	}
	if g.PermitCount() != 1 {
		t.Fatalf("a refused request granted a permit: count = %d", g.PermitCount())
	}

	// The drain receipt must not arrive while a permit is still outstanding:
	// "stopped" is only true once nothing can still write.
	select {
	case <-g.Drained():
		t.Fatal("the drain was reported while a permit was still outstanding")
	case <-time.After(20 * time.Millisecond):
	}

	held.Release()
	select {
	case <-g.Drained():
	case <-time.After(time.Second):
		t.Fatal("the drain was never reported after the last permit was released")
	}
}

// The drain closes immediately when nothing was outstanding, so a fence on an
// idle node does not hang a shutdown.
func TestFencingAnIdleGateDrainsImmediately(t *testing.T) {
	g := NewSendPermitGate()
	g.Fence()
	select {
	case <-g.Drained():
	case <-time.After(time.Second):
		t.Fatal("an idle gate never drained")
	}
}

// Release is safe to call twice and safe on a revoked permit: a handler that
// fails after fencing must not panic on its cleanup path.
func TestReleaseIsIdempotent(t *testing.T) {
	g := NewSendPermitGate()
	p, err := g.Acquire()
	if err != nil {
		t.Fatal(err)
	}
	g.Fence()
	p.Release()
	p.Release()
	if g.Outstanding() != 0 {
		t.Fatalf("outstanding = %d, want 0", g.Outstanding())
	}
	if _, err := g.Acquire(); !errors.Is(err, ErrSendPermitFenced) {
		t.Fatalf("a fenced gate granted a permit after a release: %v", err)
	}
}

// The permit must actually stop the socket, not just report itself revoked.
func TestARevokedPermitStopsTheSocket(t *testing.T) {
	s, _ := newDHCPTestServer(t)
	gate := NewSendPermitGate()
	s.SetSendPermitGate(gate)

	msg := discoverMsg(t, testMAC(70))
	resp, err := netReply()
	if err != nil {
		t.Fatal(err)
	}
	gate.Fence()

	wrote := false
	s.sendResponseBounded(resp, msg, &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 68},
		blockedConn{onWrite: func() { wrote = true }},
		"eth0", net.ParseIP(testServerIP), time.Time{})
	if wrote {
		t.Fatal("a fenced node wrote a packet to the socket")
	}
}

// An open gate must not change the existing behaviour, so the guard cannot be
// passing by refusing everything.
func TestAnOpenGateStillSends(t *testing.T) {
	s, _ := newDHCPTestServer(t)
	s.SetSendPermitGate(NewSendPermitGate())

	msg := discoverMsg(t, testMAC(71))
	resp, err := netReply()
	if err != nil {
		t.Fatal(err)
	}
	wrote := false
	s.sendResponseBounded(resp, msg, &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 68},
		blockedConn{onWrite: func() { wrote = true }},
		"eth0", net.ParseIP(testServerIP), time.Time{})
	if !wrote {
		t.Fatal("an open gate refused to send")
	}
}
