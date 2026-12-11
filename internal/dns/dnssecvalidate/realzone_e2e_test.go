package dnssecvalidate_test

import (
	"crypto"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/jincaiw/GoDDI/internal/dns/dnssecvalidate"
)

// buildSignedZone mints a real KSK and signs a real RRset with it, the way the
// product's signer does, so the resolver's verdict is exercised against actual
// cryptography rather than a stub.
func buildSignedZone(t *testing.T) (answer []dns.RR, anchor dnssecvalidate.TrustAnchor) {
	t.Helper()
	key := &dns.DNSKEY{
		Hdr:   dns.RR_Header{Name: "signed.test.", Rrtype: dns.TypeDNSKEY, Class: dns.ClassINET, Ttl: 3600},
		Flags: 257, Protocol: 3, Algorithm: dns.ECDSAP256SHA256,
	}
	gen, err := key.Generate(256)
	if err != nil {
		t.Fatal(err)
	}
	priv := gen.(crypto.Signer)

	now := time.Now().UTC()
	mk := func(name string, ip []byte) (dns.RR, *dns.RRSIG) {
		rr := &dns.A{
			Hdr: dns.RR_Header{Name: name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 300},
			A:   ip,
		}
		sig := &dns.RRSIG{
			Hdr:         dns.RR_Header{Name: name, Rrtype: dns.TypeRRSIG, Class: dns.ClassINET, Ttl: 300},
			TypeCovered: dns.TypeA, Algorithm: dns.ECDSAP256SHA256,
			Labels: uint8(dns.CountLabel(name)), OrigTtl: 300,
			Expiration: uint32(now.Add(time.Hour).Unix()),
			Inception:  uint32(now.Add(-time.Hour).Unix()),
			KeyTag:     key.KeyTag(), SignerName: "signed.test.",
		}
		if err := sig.Sign(priv, []dns.RR{rr}); err != nil {
			t.Fatal(err)
		}
		return rr, sig
	}
	a, sa := mk("www.signed.test.", []byte{192, 0, 2, 10})
	b, sb := mk("api.signed.test.", []byte{192, 0, 2, 20})
	answer = []dns.RR{a, sa, b, sb}
	anchor = dnssecvalidate.TrustAnchor{Zone: "signed.test.", KeyTag: key.KeyTag(), Alg: key.Algorithm, DNSKEY: key}
	return answer, anchor
}

// The three states a resolver must distinguish, driven by a real signed zone.
func TestRealSignedZoneValidatesSecureAndTamperingIsBogus(t *testing.T) {
	answer, anchor := buildSignedZone(t)
	now := time.Now().UTC()

	secure := new(dns.Msg)
	secure.Answer = answer
	r := dnssecvalidate.ValidateResponse(secure, []dnssecvalidate.TrustAnchor{anchor}, now)
	if !r.Secure() {
		t.Fatalf("a genuinely signed two-record answer should be secure, got %s: %s", r.State, r.Reason)
	}

	// AD is set only on that verdict.
	policy := dnssecvalidate.AnswerPolicy{}
	if serve, _ := policy.Apply(secure, r); !serve || !secure.AuthenticatedData {
		t.Fatalf("a secure answer must be served with AD set")
	}

	// Tamper with one record: the whole answer must be bogus, not partly trusted.
	tampered := secure.Copy()
	tampered.Answer[0].(*dns.A).A = []byte{203, 0, 113, 99}
	rb := dnssecvalidate.ValidateResponse(tampered, []dnssecvalidate.TrustAnchor{anchor}, now)
	if !rb.Bogus() {
		t.Fatalf("a tampered record must make the answer bogus, got %s", rb.State)
	}
	// And bogus is not served: SERVFAIL, AD clear.
	bogusMsg := new(dns.Msg)
	bogusMsg.Answer = tampered.Answer
	serve, rcode := policy.Apply(bogusMsg, rb)
	if serve {
		t.Fatalf("a bogus answer must not be served")
	}
	if rcode != dns.RcodeServerFailure {
		t.Fatalf("bogus should be SERVFAIL, got %d", rcode)
	}

	// No anchor: insecure, and AD stays clear.
	ri := dnssecvalidate.ValidateResponse(secure, nil, now)
	if ri.State != dnssecvalidate.StateInsecure {
		t.Fatalf("without an anchor nothing is proven, want insecure, got %s", ri.State)
	}
	insecureMsg := new(dns.Msg)
	insecureMsg.Answer = secure.Answer
	if serve, _ := policy.Apply(insecureMsg, ri); !serve || insecureMsg.AuthenticatedData {
		t.Fatalf("an insecure answer is served but must not carry AD")
	}
}
