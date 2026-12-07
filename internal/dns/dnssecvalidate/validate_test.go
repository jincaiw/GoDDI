package dnssecvalidate

import (
	"crypto"
	"testing"
	"time"

	"github.com/miekg/dns"
)

// signedFixture builds a real key and signs a real RRset, so the tests verify
// actual cryptography rather than a stub.
func signedFixture(t *testing.T) (rrset []dns.RR, sig *dns.RRSIG, anchor TrustAnchor, key *dns.DNSKEY) {
	t.Helper()
	// The library's own generator encodes the public key the way a DNSKEY
	// carries it, so the signature verifies the way a resolver would check it.
	key = &dns.DNSKEY{
		Hdr:       dns.RR_Header{Name: "example.test.", Rrtype: dns.TypeDNSKEY, Class: dns.ClassINET, Ttl: 3600},
		Flags:     257,
		Protocol:  3,
		Algorithm: dns.ECDSAP256SHA256,
	}
	generated, err := key.Generate(256)
	if err != nil {
		t.Fatal(err)
	}
	priv, ok := generated.(crypto.Signer)
	if !ok {
		t.Fatalf("generated key is %T, want a crypto.Signer", generated)
	}
	rrset = []dns.RR{&dns.A{
		Hdr: dns.RR_Header{Name: "www.example.test.", Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 300},
		A:   []byte{192, 0, 2, 10},
	}}
	now := time.Now().UTC()
	sig = &dns.RRSIG{
		Hdr:         dns.RR_Header{Name: "www.example.test.", Rrtype: dns.TypeRRSIG, Class: dns.ClassINET, Ttl: 300},
		TypeCovered: dns.TypeA,
		Algorithm:   dns.ECDSAP256SHA256,
		Labels:      3,
		OrigTtl:     300,
		Expiration:  uint32(now.Add(time.Hour).Unix()),
		Inception:   uint32(now.Add(-time.Hour).Unix()),
		KeyTag:      key.KeyTag(),
		SignerName:  "example.test.",
	}
	if err := sig.Sign(priv, rrset); err != nil {
		t.Fatalf("sign: %v", err)
	}
	anchor = TrustAnchor{Zone: "example.test.", KeyTag: key.KeyTag(), Alg: key.Algorithm, DNSKEY: key}
	return rrset, sig, anchor, key
}

// T016: the three states must be distinguishable. A resolver that collapses
// insecure and bogus into "not verified" serves forged data with AD set.
func TestTheThreeStatesAreDistinguishable(t *testing.T) {
	rrset, sig, anchor, _ := signedFixture(t)
	now := time.Now().UTC()

	secure := ValidateRRset(rrset, []*dns.RRSIG{sig}, []TrustAnchor{anchor}, now)
	if secure.State != StateSecure {
		t.Fatalf("a valid signature = %s (%s), want secure", secure.State, secure.Reason)
	}

	insecure := ValidateRRset(rrset, nil, []TrustAnchor{anchor}, now)
	if insecure.State != StateInsecure {
		t.Fatalf("an unsigned RRset = %s (%s), want insecure", insecure.State, insecure.Reason)
	}

	// Tamper with the data the signature covers.
	tampered := []dns.RR{&dns.A{
		Hdr: *rrset[0].Header(),
		A:   []byte{198, 51, 100, 99},
	}}
	bogus := ValidateRRset(tampered, []*dns.RRSIG{sig}, []TrustAnchor{anchor}, now)
	if bogus.State != StateBogus {
		t.Fatalf("tampered data = %s (%s), want bogus", bogus.State, bogus.Reason)
	}
}

// R6-006: an expired signature is bogus even though it verifies
// cryptographically. A signature is a statement about a window of time, and
// checking the cryptography first would let an expired one through.
func TestAnExpiredSignatureIsBogusNotSecure(t *testing.T) {
	rrset, sig, anchor, _ := signedFixture(t)
	// Move the clock past the signature's expiry without touching the data.
	future := time.Unix(int64(sig.Expiration)+60, 0).UTC()

	got := ValidateRRset(rrset, []*dns.RRSIG{sig}, []TrustAnchor{anchor}, future)
	if got.State != StateBogus {
		t.Fatalf("an expired signature = %s (%s), want bogus", got.State, got.Reason)
	}
	if got.Secure() {
		t.Fatal("an expired signature was reported as secure")
	}
}

// R6-004 / T110: a bogus answer must never carry the AD bit. This is the
// failure that makes a resolver launder forged data into a security assertion.
func TestABogusAnswerNeverCarriesAD(t *testing.T) {
	_, sig, anchor, _ := signedFixture(t)
	tampered := []dns.RR{&dns.A{
		Hdr: dns.RR_Header{Name: "www.example.test.", Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 300},
		A:   []byte{203, 0, 113, 1},
	}}
	verdict := ValidateRRset(tampered, []*dns.RRSIG{sig}, []TrustAnchor{anchor}, time.Now().UTC())

	resp := new(dns.Msg)
	resp.SetQuestion("www.example.test.", dns.TypeA)
	resp.AuthenticatedData = true // a caller that wrongly set it

	serve, rcode := AnswerPolicy{CheckingDisabled: false}.Apply(resp, verdict)
	if serve {
		t.Fatal("a bogus answer was served to a client that did not disable checking")
	}
	if rcode != dns.RcodeServerFailure {
		t.Fatalf("rcode = %s, want SERVFAIL so the resolver retries rather than caching", dns.RcodeToString[rcode])
	}
}

// R12-004: with CD=1 the client gets the data, but it must not look validated.
func TestCheckingDisabledServesTheDataWithoutClaimingSecurity(t *testing.T) {
	_, sig, anchor, _ := signedFixture(t)
	tampered := []dns.RR{&dns.A{
		Hdr: dns.RR_Header{Name: "www.example.test.", Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 300},
		A:   []byte{203, 0, 113, 1},
	}}
	verdict := ValidateRRset(tampered, []*dns.RRSIG{sig}, []TrustAnchor{anchor}, time.Now().UTC())

	resp := new(dns.Msg)
	resp.SetQuestion("www.example.test.", dns.TypeA)
	resp.AuthenticatedData = true

	serve, _ := AnswerPolicy{CheckingDisabled: true}.Apply(resp, verdict)
	if !serve {
		t.Fatal("CD=1 did not get the data")
	}
	if resp.AuthenticatedData {
		t.Fatal("a bogus answer went out with AD set because the client disabled checking")
	}
}

// R8-021: an insecure answer is not a secure one, and an ordinary client must
// not be handed the AD bit for it.
func TestAnInsecureAnswerDoesNotSetAD(t *testing.T) {
	rrset, _, anchor, _ := signedFixture(t)
	verdict := ValidateRRset(rrset, nil, []TrustAnchor{anchor}, time.Now().UTC())
	if verdict.State != StateInsecure {
		t.Fatalf("state = %s, want insecure", verdict.State)
	}
	resp := new(dns.Msg)
	resp.SetQuestion("www.example.test.", dns.TypeA)
	serve, _ := AnswerPolicy{}.Apply(resp, verdict)
	if !serve {
		t.Fatal("an insecure answer must still be served")
	}
	if resp.AuthenticatedData {
		t.Fatal("an insecure answer carried the AD bit")
	}
}

// T016: a secure answer is the only one that may carry AD.
func TestASecureAnswerSetsAD(t *testing.T) {
	rrset, sig, anchor, _ := signedFixture(t)
	verdict := ValidateRRset(rrset, []*dns.RRSIG{sig}, []TrustAnchor{anchor}, time.Now().UTC())
	resp := new(dns.Msg)
	resp.SetQuestion("www.example.test.", dns.TypeA)
	serve, _ := AnswerPolicy{}.Apply(resp, verdict)
	if !serve {
		t.Fatal("a secure answer was not served")
	}
	if !resp.AuthenticatedData {
		t.Fatal("a secure answer did not carry the AD bit")
	}
}

// Without a trust anchor nothing can be secure, and claiming bogus would break
// every zone the resolver has no anchor for.
func TestNoTrustAnchorIsInsecureNotBogus(t *testing.T) {
	rrset, sig, _, _ := signedFixture(t)
	got := ValidateRRset(rrset, []*dns.RRSIG{sig}, nil, time.Now().UTC())
	if got.State != StateInsecure {
		t.Fatalf("state = %s (%s), want insecure", got.State, got.Reason)
	}
}
