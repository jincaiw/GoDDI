package server

import (
	"net"
	"testing"

	"github.com/miekg/dns"

	"github.com/jincaiw/GoDDI/internal/dns/dnssecvalidate"
	"github.com/jincaiw/GoDDI/internal/dns/forwarder"
)

// A background prefetch writes straight into the shared cache, and a cache entry
// is served without being validated again. So the verdict has to be applied
// before the write, or a bogus answer that arrived through prefetch would be
// handed to clients for the whole TTL -- the forward path would be the only
// place that checks, and only for answers that did not come from the cache.
func TestPrefetchRefusesToCacheABogusAnswer(t *testing.T) {
	answer, anchor := signedAnswer(t)

	// Serve the signed answer with one record altered: the RRSIG is real but no
	// longer covers what is in the message, which is exactly bogus.
	tampered := make([]dns.RR, 0, len(answer))
	for _, rr := range answer {
		if a, ok := rr.(*dns.A); ok {
			copied := *a
			copied.A = []byte{203, 0, 113, 42}
			tampered = append(tampered, &copied)
			continue
		}
		tampered = append(tampered, rr)
	}

	packetConn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening upstream: %v", err)
	}
	upstream := &dns.Server{PacketConn: packetConn, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, req *dns.Msg) {
		resp := new(dns.Msg)
		resp.SetReply(req)
		resp.Answer = tampered
		_ = w.WriteMsg(resp)
	})}
	go func() { _ = upstream.ActivateAndServe() }()
	t.Cleanup(func() { _ = upstream.Shutdown() })

	srv, dnsCache := newCacheSecurityServer(t, false)
	srv.forwarder.SetForwarders([]*forwarder.Forwarder{{
		ID: "test", Protocol: "udp", Address: packetConn.LocalAddr().String(), Enabled: true,
	}})
	srv.SetTrustAnchors([]dnssecvalidate.TrustAnchor{anchor})

	if err := srv.Prefetch("www.up.test.", dns.TypeA); err == nil {
		t.Fatal("prefetch accepted a bogus answer")
	}
	if _, hit, _ := dnsCache.Get("www.up.test.", dns.TypeA); hit {
		t.Fatal("prefetch cached a bogus answer; it would be served without being validated again")
	}
}

// The control: the same path caches a genuinely signed answer. Without this the
// refusal above would also pass if prefetch were broken outright.
func TestPrefetchCachesAValidSignedAnswer(t *testing.T) {
	answer, anchor := signedAnswer(t)

	packetConn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening upstream: %v", err)
	}
	upstream := &dns.Server{PacketConn: packetConn, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, req *dns.Msg) {
		resp := new(dns.Msg)
		resp.SetReply(req)
		resp.Answer = answer
		_ = w.WriteMsg(resp)
	})}
	go func() { _ = upstream.ActivateAndServe() }()
	t.Cleanup(func() { _ = upstream.Shutdown() })

	srv, dnsCache := newCacheSecurityServer(t, false)
	srv.forwarder.SetForwarders([]*forwarder.Forwarder{{
		ID: "test", Protocol: "udp", Address: packetConn.LocalAddr().String(), Enabled: true,
	}})
	srv.SetTrustAnchors([]dnssecvalidate.TrustAnchor{anchor})

	if err := srv.Prefetch("www.up.test.", dns.TypeA); err != nil {
		t.Fatalf("prefetch rejected a valid signed answer: %v", err)
	}
	if _, hit, _ := dnsCache.Get("www.up.test.", dns.TypeA); !hit {
		t.Fatal("prefetch did not cache a valid signed answer")
	}
}
