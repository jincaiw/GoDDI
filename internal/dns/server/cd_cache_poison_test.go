package server

import (
	"net"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/jincaiw/GoDDI/internal/dns/dnssecvalidate"
	"github.com/jincaiw/GoDDI/internal/dns/forwarder"
)

// H2: a CD=1 client asks the resolver to hand over the data even though
// validation failed. Honoured -- but such an answer must never enter the shared
// cache, because a cache hit is served without being validated again and every
// later CD=0 client would receive the bogus data as if it were good.
//
// The upstream here returns a signature-stripped answer for a name inside the
// anchored zone: the cheapest attack there is.
func TestACDBogusAnswerIsNotCachedForOtherClients(t *testing.T) {
	answer, anchor := signedAnswer(t)
	stripped := make([]dns.RR, 0, len(answer))
	for _, rr := range answer {
		if a, ok := rr.(*dns.A); ok {
			copied := *a
			copied.A = []byte{203, 0, 113, 77}
			stripped = append(stripped, &copied)
			continue
		}
		stripped = append(stripped, rr)
	}

	packetConn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening upstream: %v", err)
	}
	upstream := &dns.Server{PacketConn: packetConn, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, req *dns.Msg) {
		resp := new(dns.Msg)
		resp.SetReply(req)
		resp.Answer = stripped
		_ = w.WriteMsg(resp)
	})}
	go func() { _ = upstream.ActivateAndServe() }()
	t.Cleanup(func() { _ = upstream.Shutdown() })

	srv, dnsCache := newCacheSecurityServer(t, false)
	srv.forwarder.SetForwarders([]*forwarder.Forwarder{{
		ID: "test", Protocol: "udp", Address: packetConn.LocalAddr().String(), Enabled: true,
	}})
	srv.SetTrustAnchors([]dnssecvalidate.TrustAnchor{anchor})

	// The poisoning request: CD=1, no DO bit, so the answer would be cached if
	// the CD flag did not exclude it.
	req := new(dns.Msg)
	req.SetQuestion("www.up.test.", dns.TypeA)
	req.RecursionDesired = true
	req.CheckingDisabled = true
	writer := &memoryResponseWriter{remote: &net.UDPAddr{IP: net.ParseIP("8.8.8.8"), Port: 53000}}
	(&DNSHandler{server: srv}).ServeDNS(writer, req)
	if writer.msg == nil {
		t.Fatal("the CD=1 client received no answer at all")
	}

	// The poison must not be in the shared cache.
	if _, hit, _ := dnsCache.Get("www.up.test.", dns.TypeA); hit {
		t.Fatal("a bogus CD=1 answer was cached; every later CD=0 client would receive it")
	}

	// And it must not carry AD: the answer was validated as bogus, so claiming
	// AD would be a lie whatever the flag said.
	if writer.msg.AuthenticatedData {
		t.Fatal("a bogus answer served under CD=1 must not carry AD")
	}
}

var _ = time.Now
