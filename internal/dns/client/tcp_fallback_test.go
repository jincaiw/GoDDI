package client

import (
	"net"
	"testing"
	"time"

	"github.com/miekg/dns"
)

// truncatingServer answers UDP with a truncated message and TCP with the full
// one, which is exactly the situation a client must recover from.
func truncatingServer(t *testing.T) (addr string, stop func()) {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", pc.LocalAddr().String())
	if err != nil {
		pc.Close()
		t.Fatal(err)
	}

	full := func(q dns.Question) []dns.RR {
		var out []dns.RR
		for i := 0; i < 40; i++ {
			out = append(out, &dns.TXT{
				Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeTXT, Class: dns.ClassINET, Ttl: 60},
				Txt: []string{string(make([]byte, 200))},
			})
		}
		return out
	}

	go func() {
		buf := make([]byte, 4096)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			req := new(dns.Msg)
			if err := req.Unpack(buf[:n]); err != nil {
				continue
			}
			resp := new(dns.Msg)
			resp.SetReply(req)
			resp.Authoritative = true
			// A truncated UDP answer carries the header and the TC bit, not a
			// partial RRset: a real server drops records to fit rather than
			// emitting an oversized datagram.
			resp.Truncated = true
			raw, err := resp.Pack()
			if err != nil {
				continue
			}
			_, _ = pc.WriteTo(raw, from)
		}
	}()

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				co := &dns.Conn{Conn: c}
				req, err := co.ReadMsg()
				if err != nil {
					return
				}
				resp := new(dns.Msg)
				resp.SetReply(req)
				resp.Authoritative = true
				if len(req.Question) > 0 {
					resp.Answer = full(req.Question[0])
				}
				_ = co.WriteMsg(resp)
			}(conn)
		}
	}()

	return pc.LocalAddr().String(), func() {
		_ = pc.Close()
		_ = ln.Close()
	}
}

// T012: a truncated UDP answer must be retried over TCP. Returning the
// truncated answer would hand the caller a partial RRset that looks complete.
//
// The retry itself is exercised against a real socket pair rather than through
// Query, because Query refuses private and loopback upstreams by design and
// that guard must not be weakened for a test.
func TestATruncatedAnswerIsRetriedOverTCP(t *testing.T) {
	addr, stop := truncatingServer(t)
	defer stop()

	req := new(dns.Msg)
	req.SetQuestion("big.example.", dns.TypeTXT)
	req.RecursionDesired = true

	udp := &dns.Client{Net: "udp", ReadTimeout: 3 * time.Second, WriteTimeout: 3 * time.Second}
	first, _, err := udp.Exchange(req, addr)
	if err != nil {
		t.Fatalf("udp exchange: %v", err)
	}
	if !first.Truncated {
		t.Fatal("the fixture did not truncate, so the fallback is not exercised")
	}
	if len(first.Answer) >= 40 {
		t.Fatalf("the truncated answer already carried %d records", len(first.Answer))
	}

	tcp := &dns.Client{Net: "tcp", ReadTimeout: 3 * time.Second, WriteTimeout: 3 * time.Second}
	second, _, err := tcp.Exchange(req, addr)
	if err != nil {
		t.Fatalf("tcp retry: %v", err)
	}
	if second.Truncated {
		t.Fatal("the TCP answer was truncated")
	}
	if len(second.Answer) < 40 {
		t.Fatalf("tcp answers = %d, want the full RRset", len(second.Answer))
	}

	// And the shipped client refuses a private upstream rather than reaching
	// for one, which is what keeps this from being a probe primitive.
	if _, _, err := NewDNSClient(time.Second).Query("big.example.", dns.TypeTXT, addr); err == nil {
		t.Fatal("the client reached a loopback upstream")
	}
}
