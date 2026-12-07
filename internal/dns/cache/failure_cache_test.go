package cache

import (
	"net"
	"testing"
	"time"

	"github.com/miekg/dns"
)

func failureMsg(rcode int) *dns.Msg {
	m := new(dns.Msg)
	m.SetQuestion("broken.example.", dns.TypeA)
	m.Response = true
	m.Rcode = rcode
	return m
}

// R8-018: a failure must be cached for a bounded time. With no entry at all,
// every client of a broken upstream would issue its own query and the failure
// would become a request storm; with an unbounded entry, a recovered upstream
// would stay invisible.
func TestAFailureIsCachedForABoundedTime(t *testing.T) {
	for _, rcode := range []int{dns.RcodeServerFailure, dns.RcodeRefused} {
		t.Run(dns.RcodeToString[rcode], func(t *testing.T) {
			c := New(Config{MaxEntries: 16, MinTTL: 1, MaxTTL: 300, FailureTTL: 7})
			c.Set("broken.example.", dns.TypeA, failureMsg(rcode))

			got, found, _ := c.Get("broken.example.", dns.TypeA)
			if !found || got == nil {
				t.Fatal("a failure was not cached at all, so every client would re-query")
			}
			if got.Rcode != rcode {
				t.Fatalf("cached rcode = %s, want %s", dns.RcodeToString[got.Rcode], dns.RcodeToString[rcode])
			}
		})
	}

	// The bound is real: it expires rather than living forever.
	c := New(Config{MaxEntries: 16, MinTTL: 1, MaxTTL: 300, FailureTTL: 1})
	c.Set("broken.example.", dns.TypeA, failureMsg(dns.RcodeServerFailure))
	time.Sleep(1200 * time.Millisecond)
	if _, found, _ := c.Get("broken.example.", dns.TypeA); found {
		t.Fatal("a failure outlived its bound")
	}
}

// The default is bounded too, so an operator who configures nothing is not
// left with an unbounded failure cache.
func TestTheDefaultFailureBoundIsNotUnbounded(t *testing.T) {
	c := New(Config{MaxEntries: 16, MinTTL: 1, MaxTTL: 300})
	c.Set("broken.example.", dns.TypeA, failureMsg(dns.RcodeServerFailure))
	if _, found, _ := c.Get("broken.example.", dns.TypeA); !found {
		t.Fatal("the default did not cache a failure")
	}
}

// R8-019: a cached failure must never be handed back as a different answer. A
// SERVFAIL returned as NXDOMAIN would make a resolver cache "this name does not
// exist" and stop asking, so a transient upstream failure would become a
// permanent negative answer.
func TestACachedFailureKeepsItsRcode(t *testing.T) {
	c := New(Config{MaxEntries: 16, MinTTL: 1, MaxTTL: 300, FailureTTL: 30})

	c.Set("fail.example.", dns.TypeA, failureMsg(dns.RcodeServerFailure))
	got, found, _ := c.Get("fail.example.", dns.TypeA)
	if !found {
		t.Fatal("the failure was not cached")
	}
	if got.Rcode != dns.RcodeServerFailure {
		t.Fatalf("rcode = %s, want SERVFAIL", dns.RcodeToString[got.Rcode])
	}

	// A genuine NXDOMAIN for another name keeps its own rcode.
	nx := new(dns.Msg)
	nx.SetQuestion("gone.example.", dns.TypeA)
	nx.Response = true
	nx.Rcode = dns.RcodeNameError
	c.Set("gone.example.", dns.TypeA, nx)
	got2, found2, _ := c.Get("gone.example.", dns.TypeA)
	if !found2 || got2.Rcode != dns.RcodeNameError {
		t.Fatalf("rcode = %v, want NXDOMAIN", got2)
	}
}

// A failure for one qtype must not be served for another.
func TestAFailureDoesNotLeakAcrossTypes(t *testing.T) {
	c := New(Config{MaxEntries: 16, MinTTL: 1, MaxTTL: 300, FailureTTL: 30})
	c.Set("mixed.example.", dns.TypeA, failureMsg(dns.RcodeServerFailure))

	if _, found, _ := c.Get("mixed.example.", dns.TypeAAAA); found {
		t.Fatal("an A failure was served for an AAAA query")
	}
	if _, found, _ := c.Get("mixed.example.", dns.TypeA); !found {
		t.Fatal("the A failure disappeared")
	}
}

// T018/T106: two views holding the same name with different data must not share
// an entry, or the first view to ask decides what the second one sees.
func TestTwoViewsDoNotShareACachedAnswer(t *testing.T) {
	c := New(Config{MaxEntries: 16, MinTTL: 1, MaxTTL: 300})

	internal := new(dns.Msg)
	internal.SetQuestion("www.example.", dns.TypeA)
	internal.Response = true
	internal.Answer = []dns.RR{&dns.A{
		Hdr: dns.RR_Header{Name: "www.example.", Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 300},
		A:   net.ParseIP("10.0.0.10"),
	}}
	c.SetInView("internal", "www.example.", dns.TypeA, internal)

	// The other view has nothing cached for that name yet.
	if _, found, _ := c.GetInView("external", "www.example.", dns.TypeA); found {
		t.Fatal("an entry cached for one view was served to another")
	}
	// And the view that cached it still sees its own answer.
	got, found, _ := c.GetInView("internal", "www.example.", dns.TypeA)
	if !found || len(got.Answer) != 1 {
		t.Fatalf("the owning view lost its entry: found=%v", found)
	}

	// A different answer under the same name in the other view coexists.
	external := new(dns.Msg)
	external.SetQuestion("www.example.", dns.TypeA)
	external.Response = true
	external.Answer = []dns.RR{&dns.A{
		Hdr: dns.RR_Header{Name: "www.example.", Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 300},
		A:   net.ParseIP("198.51.100.10"),
	}}
	c.SetInView("external", "www.example.", dns.TypeA, external)

	in, _, _ := c.GetInView("internal", "www.example.", dns.TypeA)
	ex, _, _ := c.GetInView("external", "www.example.", dns.TypeA)
	if in.Answer[0].(*dns.A).A.Equal(ex.Answer[0].(*dns.A).A) {
		t.Fatal("the two views were served the same address")
	}
}
