package server

import (
	"crypto"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/jincaiw/GoDDI/internal/dns/dnssecvalidate"
)

// signedAnswer mints a real key and signs a real A record so validateUpstream
// is exercised against actual cryptography.
func signedAnswer(t *testing.T) ([]dns.RR, dnssecvalidate.TrustAnchor) {
	t.Helper()
	key := &dns.DNSKEY{
		Hdr:   dns.RR_Header{Name: "up.test.", Rrtype: dns.TypeDNSKEY, Class: dns.ClassINET, Ttl: 3600},
		Flags: 257, Protocol: 3, Algorithm: dns.ECDSAP256SHA256,
	}
	gen, err := key.Generate(256)
	if err != nil {
		t.Fatal(err)
	}
	priv := gen.(crypto.Signer)
	now := time.Now().UTC()
	rr := &dns.A{
		Hdr: dns.RR_Header{Name: "www.up.test.", Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 300},
		A:   []byte{192, 0, 2, 55},
	}
	sig := &dns.RRSIG{
		Hdr:         dns.RR_Header{Name: "www.up.test.", Rrtype: dns.TypeRRSIG, Class: dns.ClassINET, Ttl: 300},
		TypeCovered: dns.TypeA, Algorithm: dns.ECDSAP256SHA256,
		Labels: 3, OrigTtl: 300,
		Expiration: uint32(now.Add(time.Hour).Unix()),
		Inception:  uint32(now.Add(-time.Hour).Unix()),
		KeyTag:     key.KeyTag(), SignerName: "up.test.",
	}
	if err := sig.Sign(priv, []dns.RR{rr}); err != nil {
		t.Fatal(err)
	}
	return []dns.RR{rr, sig}, dnssecvalidate.TrustAnchor{
		Zone: "up.test.", KeyTag: key.KeyTag(), Alg: key.Algorithm, DNSKEY: key,
	}
}

// With no anchors configured the verdict path must be a no-op: an unsigned
// deployment keeps serving exactly what it served before.
func TestValidateUpstreamIsANoOpWithoutTrustAnchors(t *testing.T) {
	s := &Server{}
	req := new(dns.Msg)
	req.SetQuestion("www.up.test.", dns.TypeA)
	resp := new(dns.Msg)
	resp.SetReply(req)
	resp.Answer = []dns.RR{&dns.A{
		Hdr: dns.RR_Header{Name: "www.up.test.", Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 300},
		A:   []byte{192, 0, 2, 55},
	}}
	serve, rcode := s.validateUpstream(req, resp)
	if !serve {
		t.Fatalf("an unconfigured resolver must serve the answer")
	}
	if rcode != dns.RcodeSuccess {
		t.Fatalf("rcode should be untouched, got %d", rcode)
	}
	if resp.AuthenticatedData {
		t.Fatalf("an unvalidated answer must not carry AD")
	}
}

// With an anchor the three states must reach the caller as decisions: secure is
// served with AD, tampered is refused with SERVFAIL, and an unsigned answer is
// served with AD clear.
func TestValidateUpstreamDecidesTheThreeStates(t *testing.T) {
	answer, anchor := signedAnswer(t)
	s := &Server{}
	s.SetTrustAnchors([]dnssecvalidate.TrustAnchor{anchor})
	req := new(dns.Msg)
	req.SetQuestion("www.up.test.", dns.TypeA)

	secure := new(dns.Msg)
	secure.SetReply(req)
	secure.Answer = append([]dns.RR{}, answer...)
	if serve, rcode := s.validateUpstream(req, secure); !serve || rcode != dns.RcodeSuccess {
		t.Fatalf("a secure answer should be served, serve=%v rcode=%d", serve, rcode)
	}
	if !secure.AuthenticatedData {
		t.Fatalf("a secure answer must carry AD")
	}

	tampered := new(dns.Msg)
	tampered.SetReply(req)
	tampered.Answer = append([]dns.RR{}, answer...)
	tampered.Answer[0].(*dns.A).A = []byte{203, 0, 113, 7}
	if serve, rcode := s.validateUpstream(req, tampered); serve || rcode != dns.RcodeServerFailure {
		t.Fatalf("a tampered answer must be refused with SERVFAIL, serve=%v rcode=%d", serve, rcode)
	}

	// An answer for a name outside every anchored zone is genuinely unsigned:
	// the resolver cannot judge it and must serve it with AD clear.
	unsignedQ := new(dns.Msg)
	unsignedQ.SetQuestion("plain.other.test.", dns.TypeA)
	unsigned := new(dns.Msg)
	unsigned.SetReply(unsignedQ)
	unsigned.Answer = []dns.RR{&dns.A{
		Hdr: dns.RR_Header{Name: "plain.other.test.", Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 300},
		A:   []byte{192, 0, 2, 55},
	}}
	if serve, _ := s.validateUpstream(unsignedQ, unsigned); !serve {
		t.Fatalf("an unsigned answer outside the anchors is insecure, not refused")
	}
	if unsigned.AuthenticatedData {
		t.Fatalf("an insecure answer must not carry AD")
	}

	// A signature-stripped answer for a name INSIDE the anchored zone is the
	// downgrade an on-path attacker performs: bogus, refused, not served.
	stripped := new(dns.Msg)
	stripped.SetReply(req)
	stripped.Answer = []dns.RR{&dns.A{
		Hdr: dns.RR_Header{Name: "www.up.test.", Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 300},
		A:   []byte{192, 0, 2, 55},
	}}
	if serve, rcode := s.validateUpstream(req, stripped); serve || rcode != dns.RcodeServerFailure {
		t.Fatalf("a signature-stripped answer inside the anchor must be refused with SERVFAIL, serve=%v rcode=%d", serve, rcode)
	}
}
