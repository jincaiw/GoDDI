package lease

import (
	"encoding/binary"
	"testing"
)

// The probe has to be a real exchange, not just a socket open: opening a raw
// socket proves nothing about the peer, so a probe that stopped there could never
// report an address as in use and the ping-check knob did nothing. These tests
// exercise the wire format without needing a network.

func TestICMPEchoIsAWellFormedRequest(t *testing.T) {
	msg := icmpEcho(0x1234, 1, []byte("payload"))
	if msg[0] != 8 {
		t.Fatalf("type = %d, want 8 (echo request)", msg[0])
	}
	if msg[1] != 0 {
		t.Fatalf("code = %d, want 0", msg[1])
	}
	if got := binary.BigEndian.Uint16(msg[4:6]); got != 0x1234 {
		t.Fatalf("id = %#x, want 0x1234", got)
	}
	// A checksum of the whole message must verify to zero.
	if icmpChecksum(msg) != 0 {
		t.Fatalf("the checksum does not verify; the kernel would drop this packet")
	}
}

// A reply to our own probe is recognised; anything else is not.
func TestICMPEchoReplyMatchesOnlyOurReply(t *testing.T) {
	request := icmpEcho(0x1234, 1, []byte("x"))

	// Turn the request into a reply the way a peer would: type 0, recomputed
	// checksum.
	reply := make([]byte, len(request))
	copy(reply, request)
	reply[0] = 0
	binary.BigEndian.PutUint16(reply[2:4], 0)
	binary.BigEndian.PutUint16(reply[2:4], icmpChecksum(reply))

	if !icmpEchoReply(reply, 0x1234, 1) {
		t.Fatal("a matching echo reply was not recognised; a conflict could never be detected")
	}
	if icmpEchoReply(reply, 0x9999, 1) {
		t.Fatal("a reply to another probe was accepted")
	}
	if icmpEchoReply(reply, 0x1234, 2) {
		t.Fatal("a reply to another sequence was accepted")
	}
	// The request itself (type 8) is not a reply.
	if icmpEchoReply(request, 0x1234, 1) {
		t.Fatal("our own outgoing request was mistaken for a reply")
	}

	// A platform whose read path includes the IPv4 header must still match.
	withHeader := make([]byte, 20+len(reply))
	withHeader[0] = 0x45 // version 4, IHL 5
	copy(withHeader[20:], reply)
	if !icmpEchoReply(withHeader, 0x1234, 1) {
		t.Fatal("a reply carrying the IPv4 header was not recognised")
	}
}

// A probe cannot run without a raw socket, and not running is never permission.
func TestADisabledOrUnprobeableAddressReportsFailed(t *testing.T) {
	old := PingCheckEnabled
	defer func() { PingCheckEnabled = old }()

	PingCheckEnabled = false
	if got := ProbeAddress("192.0.2.1"); got != ProbeFailed {
		t.Fatalf("disabled probe = %s, want failed", got)
	}
	PingCheckEnabled = true
	// An IPv6 address cannot go through the IPv4 ICMP socket.
	if got := ProbeAddress("2001:db8::1"); got != ProbeFailed {
		t.Fatalf("v6 probe = %s, want failed", got)
	}
}
