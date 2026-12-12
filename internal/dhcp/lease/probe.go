package lease

import (
	"encoding/binary"
	"net"
	"os"
	"time"
)

// probeTimeout bounds one conflict probe.
//
// A probe is a safety check, not a service: an address that does not answer
// within this window is treated as free, because the alternative -- treating a
// silent network as "in use" -- stops the scope from allocating.
const probeTimeout = 800 * time.Millisecond

// icmpEcho builds an ICMPv4 echo request. The kernel does not fill in the
// identifier for a raw socket, so one is chosen here and matched on the reply.
func icmpEcho(id, seq uint16, payload []byte) []byte {
	msg := make([]byte, 8+len(payload))
	msg[0] = 8 // echo request
	msg[1] = 0 // code
	binary.BigEndian.PutUint16(msg[4:6], id)
	binary.BigEndian.PutUint16(msg[6:8], seq)
	copy(msg[8:], payload)
	binary.BigEndian.PutUint16(msg[2:4], icmpChecksum(msg))
	return msg
}

// icmpChecksum is the internet checksum RFC 1071 specifies.
func icmpChecksum(b []byte) uint16 {
	var sum uint32
	for i := 0; i+1 < len(b); i += 2 {
		sum += uint32(binary.BigEndian.Uint16(b[i : i+2]))
	}
	if len(b)%2 == 1 {
		sum += uint32(b[len(b)-1]) << 8
	}
	for sum>>16 != 0 {
		sum = (sum & 0xffff) + (sum >> 16)
	}
	return ^uint16(sum)
}

// icmpEchoReply reports whether b carries the echo reply this probe sent.
//
// A raw ICMP socket's read path may or may not include the IPv4 header depending
// on the platform, so a leading header is skipped when present rather than
// assumed either way.
func icmpEchoReply(b []byte, id, seq uint16) bool {
	if len(b) >= 20 && b[0]>>4 == 4 {
		ihl := int(b[0]&0x0f) * 4
		if ihl >= 20 && ihl <= len(b) {
			b = b[ihl:]
		}
	}
	if len(b) < 8 {
		return false
	}
	if b[0] != 0 { // echo reply
		return false
	}
	return binary.BigEndian.Uint16(b[4:6]) == id && binary.BigEndian.Uint16(b[6:8]) == seq
}

// probeAddressOnce sends one ICMP echo request and reports what came back.
//
// This is a real exchange, not just a socket open. Opening a raw socket proves
// nothing about the peer -- the kernel accepts it without sending anything -- so a
// probe that stopped there could never report an address as in use, and the
// ping-check knob did nothing at all. A conflict check that cannot find a conflict
// is worse than no check: an operator trusts it.
func probeAddressOnce(ip string) ProbeResult {
	conn, err := net.DialTimeout("ip4:icmp", ip, probeTimeout)
	if err != nil {
		// No raw socket: this process cannot tell. Not knowing is not permission.
		return ProbeFailed
	}
	defer func() { _ = conn.Close() }()

	id := uint16(os.Getpid() & 0xffff)
	const seq = 1
	if _, err := conn.Write(icmpEcho(id, seq, []byte("goddi-conflict-probe"))); err != nil {
		return ProbeFailed
	}
	if err := conn.SetReadDeadline(time.Now().Add(probeTimeout)); err != nil {
		return ProbeFailed
	}

	buf := make([]byte, 1500)
	for {
		n, err := conn.Read(buf)
		if err != nil {
			// Silence within the window is the absence of evidence of a conflict.
			return ProbeFree
		}
		if icmpEchoReply(buf[:n], id, seq) {
			return ProbeInUse
		}
		// Some other ICMP traffic (an unrelated error report, a message for a
		// different probe) -- keep waiting for ours until the deadline.
	}
}
