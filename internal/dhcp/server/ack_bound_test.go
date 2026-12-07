package server

import (
	"errors"
	"net"
	"testing"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/jincaiw/GoDDI/internal/dhcp/ackattempt"
	"github.com/jincaiw/GoDDI/internal/dhcp/lease"
)

// blockedConn is a PacketConn that reports whether anything was written and
// otherwise refuses, so a test can tell "withheld" from "attempted".
type blockedConn struct{ onWrite func() }

func (c blockedConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	if c.onWrite != nil {
		c.onWrite()
	}
	return len(b), nil
}
func (c blockedConn) ReadFrom([]byte) (int, net.Addr, error) { return 0, nil, errors.New("unused") }
func (c blockedConn) Close() error                           { return nil }
func (c blockedConn) LocalAddr() net.Addr                    { return &net.UDPAddr{} }
func (c blockedConn) SetDeadline(time.Time) error            { return nil }
func (c blockedConn) SetReadDeadline(time.Time) error        { return nil }
func (c blockedConn) SetWriteDeadline(time.Time) error       { return nil }

func netReply() (*dhcpv4.DHCPv4, error) {
	return dhcpv4.New(dhcpv4.WithMessageType(dhcpv4.MessageTypeAck))
}

type recordingAttempts struct {
	attempts []ackattempt.Attempt
	failWith error
}

func (r *recordingAttempts) RecordAttempt(a ackattempt.Attempt) error {
	if r.failWith != nil {
		return r.failWith
	}
	r.attempts = append(r.attempts, a)
	return nil
}

// A committed ACK whose send bound has passed must not reach the wire. The
// client retries; what it must not get is a late promise for an address the
// server may already be giving away.
func TestALateAckIsWithheld(t *testing.T) {
	s, _ := newDHCPTestServer(t)
	msg := discoverMsg(t, testMAC(40))
	resp, err := netReply()
	if err != nil {
		t.Fatal(err)
	}
	wrote := false
	s.sendResponseBounded(resp, msg, &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 68},
		blockedConn{onWrite: func() { wrote = true }},
		"eth0", net.ParseIP(testServerIP), time.Now().UTC().Add(-time.Second))
	if wrote {
		t.Fatal("an ACK past its send bound reached the socket")
	}
}

// Inside the bound the same response is written normally, so the guard cannot
// be passing by refusing everything.
func TestAnAckInsideTheBoundIsSent(t *testing.T) {
	s, _ := newDHCPTestServer(t)
	msg := discoverMsg(t, testMAC(41))
	resp, err := netReply()
	if err != nil {
		t.Fatal(err)
	}
	wrote := false
	s.sendResponseBounded(resp, msg, &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 68},
		blockedConn{onWrite: func() { wrote = true }},
		"eth0", net.ParseIP(testServerIP), time.Now().UTC().Add(time.Minute))
	if !wrote {
		t.Fatal("an ACK inside its bound was not sent")
	}
}

// The bound belongs to one transaction. A retransmission must not inherit the
// first attempt's window, or a blocked socket would silently extend a promise.
func TestARetransmissionDoesNotInheritTheFirstWindow(t *testing.T) {
	s, _ := newDHCPTestServer(t)
	msg := discoverMsg(t, testMAC(42))
	s.setPendingAckDeadline(msg, time.Now().UTC().Add(time.Minute))
	if s.takeAckDeadline(msg).IsZero() {
		t.Fatal("the bound was not stored")
	}
	if !s.takeAckDeadline(msg).IsZero() {
		t.Fatal("the bound survived its transaction and could be reused by a retransmission")
	}
}

// A recorder that refuses means the ACK must not go out: an unrecorded promise
// is not a promise.
func TestAnUnrecordableAttemptWithholdsTheAck(t *testing.T) {
	s, _ := newDHCPTestServer(t)
	rec := &recordingAttempts{failWith: errors.New("store down")}
	s.SetAckAttemptRecorder(rec)
	if _, err := s.recordAckAttempt(nil, time.Hour); err != nil {
		t.Fatalf("a nil lease must not reach the recorder: %v", err)
	}
	// A real lease with a failing recorder must surface the failure.
	l := &lease.Lease{ID: "lease-x", Generation: 1}
	if _, err := s.recordAckAttempt(l, time.Hour); err == nil {
		t.Fatal("a failing recorder was reported as success")
	}
	// A working recorder records the window and returns its bound.
	ok := &recordingAttempts{}
	s.SetAckAttemptRecorder(ok)
	deadline, err := s.recordAckAttempt(l, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if deadline.IsZero() || len(ok.attempts) != 1 {
		t.Fatalf("deadline = %v, attempts = %d", deadline, len(ok.attempts))
	}
	if ok.attempts[0].LeaseID != "lease-x" || ok.attempts[0].LeaseVersion != 1 {
		t.Fatalf("attempt = %+v", ok.attempts[0])
	}
}
