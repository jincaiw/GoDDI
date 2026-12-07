package server

import (
	"net"
	"testing"
	"time"

	"github.com/jincaiw/GoDDI/internal/config"
	"github.com/jincaiw/GoDDI/internal/dns/cache"
	"github.com/jincaiw/GoDDI/internal/dns/filter"
	"github.com/jincaiw/GoDDI/internal/dns/forwarder"
	"github.com/miekg/dns"
)

func rdServer(t *testing.T) (*Server, *cache.Cache) {
	t.Helper()
	cfg := &config.Config{}
	cfg.DNS.Recursion.Enabled = true
	cfg.DNS.Recursion.AllowNets = []string{"0.0.0.0/0", "::/0"}
	c := cache.New(cache.Config{MaxEntries: 16, MinTTL: 60, MaxTTL: 300})
	fwd := forwarder.NewForwarderGroup(forwarder.StrategySequential, 200*time.Millisecond)
	return New(cfg, c, filter.NewFilterEngine(false), fwd, nil, nil, nil), c
}

func ask(srv *Server, name string, rd bool) *dns.Msg {
	req := new(dns.Msg)
	req.SetQuestion(dns.Fqdn(name), dns.TypeA)
	req.RecursionDesired = rd
	w := &memoryResponseWriter{remote: &net.UDPAddr{IP: net.ParseIP("8.8.8.8"), Port: 53000}}
	(&DNSHandler{server: srv}).ServeDNS(w, req)
	return w.msg
}

// A client that does not want recursion must not cause an upstream query. The
// forwarder group here has no reachable upstream, so an attempted forward would
// take the full timeout; a refusal returns at once. The refusal is also the
// honest answer: this server is not authoritative for the name and holds no
// cached data.
func TestRDZeroNeverTriggersUpstreamRecursion(t *testing.T) {
	srv, _ := rdServer(t)
	start := time.Now()
	resp := ask(srv, "cold.example.", false)
	elapsed := time.Since(start)

	if resp == nil {
		t.Fatal("RD=0 got no response at all")
	}
	if resp.Rcode != dns.RcodeRefused {
		t.Fatalf("rcode = %s, want REFUSED", dns.RcodeToString[resp.Rcode])
	}
	if resp.RecursionAvailable {
		t.Fatal("a refusal advertised recursion available")
	}
	// The forward timeout is 200ms per upstream; an attempted forward would
	// cost at least that. Anything faster proves no upstream was contacted.
	if elapsed > 150*time.Millisecond {
		t.Fatalf("RD=0 took %s, which means an upstream was contacted", elapsed)
	}
}

// The same query with RD=1 must not be refused for "recursion not desired":
// the gate is a real branch on the client's RD bit, not a blanket refusal. The
// forwarder group has no reachable upstream here, so the answer is SERVFAIL
// rather than a policy refusal.
func TestRDOneIsNotRefusedForRecursionPolicy(t *testing.T) {
	srv, _ := rdServer(t)
	resp := ask(srv, "cold.example.", true)

	if resp == nil {
		t.Fatal("RD=1 got no response")
	}
	if resp.Rcode == dns.RcodeRefused {
		t.Fatal("RD=1 was refused by the recursion-desired policy")
	}
}

// A cached answer may still be served to an RD=0 client: no upstream is
// contacted, so nothing leaks. The cached rcode must survive, or a cached
// NXDOMAIN would be handed back as NOERROR.
func TestRDZeroIsAnsweredFromCacheWithoutAnUpstream(t *testing.T) {
	srv, c := rdServer(t)

	positive := new(dns.Msg)
	positive.SetQuestion("warm.example.", dns.TypeA)
	positive.Response = true
	positive.Answer = []dns.RR{&dns.A{
		Hdr: dns.RR_Header{Name: "warm.example.", Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 120},
		A:   net.ParseIP("192.0.2.10"),
	}}
	c.Set("warm.example.", dns.TypeA, positive)

	start := time.Now()
	resp := ask(srv, "warm.example.", false)
	elapsed := time.Since(start)
	if resp == nil || resp.Rcode != dns.RcodeSuccess {
		t.Fatalf("cached RD=0 answer = %v", resp)
	}
	if len(resp.Answer) != 1 {
		t.Fatalf("cached RD=0 answer carried %d records", len(resp.Answer))
	}
	if elapsed > 150*time.Millisecond {
		t.Fatalf("a cached RD=0 answer took %s, so an upstream was contacted", elapsed)
	}

	// A cached NXDOMAIN must not be turned into NOERROR by the reply builder.
	negative := new(dns.Msg)
	negative.SetQuestion("gone.example.", dns.TypeA)
	negative.Response = true
	negative.Rcode = dns.RcodeNameError
	c.Set("gone.example.", dns.TypeA, negative)
	if got := ask(srv, "gone.example.", false); got == nil || got.Rcode != dns.RcodeNameError {
		t.Fatalf("cached NXDOMAIN answered as %v", got)
	}
}
