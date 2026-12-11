package server

import (
	"net"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/jincaiw/GoDDI/internal/dns/dnssecvalidate"
)

// dnssecCaptureWriter records the message a real server writes, so a test can feed
// that exact answer into the validator instead of hand-building one.
type dnssecCaptureWriter struct {
	msg *dns.Msg
}

func (c *dnssecCaptureWriter) LocalAddr() net.Addr {
	return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 53}
}
func (c *dnssecCaptureWriter) RemoteAddr() net.Addr {
	return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 53000}
}
func (c *dnssecCaptureWriter) WriteMsg(m *dns.Msg) error   { c.msg = m.Copy(); return nil }
func (c *dnssecCaptureWriter) Write(b []byte) (int, error) { return len(b), nil }
func (c *dnssecCaptureWriter) Close() error                { return nil }
func (c *dnssecCaptureWriter) TsigStatus() error           { return nil }
func (c *dnssecCaptureWriter) TsigTimersOnly(bool)         {}
func (c *dnssecCaptureWriter) Hijack()                     {}

// ORB-010 / T020: a resolver must reach a verdict on an answer that came off a
// real signing server, not on a hand-built message. The server here is the
// product's own DNSSEC responder over a genuinely signed zone; the validator is
// handed exactly what that server wrote.
func TestASignedUpstreamAnswerValidatesSecure(t *testing.T) {
	srv, dbh, zoneName := newSignedTestServer(t, true, dnssecTestSecret)

	// The KSK the server signed with is the trust anchor a validating resolver
	// would be configured with out of band.
	req := new(dns.Msg)
	req.SetQuestion("www."+zoneName, dns.TypeA)
	req.SetEdns0(4096, true) // DO=1: ask for signatures
	w := &dnssecCaptureWriter{}
	(&DNSHandler{server: srv}).ServeDNS(w, req)
	if w.msg == nil {
		t.Fatal("the server wrote no response")
	}
	if w.msg.Rcode != dns.RcodeSuccess {
		t.Fatalf("query failed with rcode %d", w.msg.Rcode)
	}
	sigs := dnssecvalidate.SignaturesFor(w.msg.Answer, dns.TypeA)
	if len(sigs) == 0 {
		t.Fatalf("the signed zone answered without an RRSIG; answer=%v", w.msg.Answer)
	}

	// Anchor on the key that actually signed the answer. The tag comes from the
	// RRSIG, so the test cannot silently anchor on a different key than the
	// server used.
	signingTag := sigs[0].KeyTag
	var signPub, signAlg string
	if err := dbh.QueryRow(`SELECT public_key, algorithm FROM dns_dnssec_keys
		WHERE zone_id = 'z1' AND key_tag = ? AND enabled = 1 LIMIT 1`, int(signingTag)).
		Scan(&signPub, &signAlg); err != nil {
		t.Fatalf("read the key that signed the answer (tag %d): %v", signingTag, err)
	}
	signNum := algNumber(t, signAlg)
	signKey := &dns.DNSKEY{
		Hdr:   dns.RR_Header{Name: zoneName, Rrtype: dns.TypeDNSKEY, Class: dns.ClassINET, Ttl: 3600},
		Flags: 256, Protocol: 3, Algorithm: signNum, PublicKey: signPub,
	}
	if signKey.KeyTag() != signingTag {
		t.Fatalf("reconstructed DNSKEY tag %d does not match the signing tag %d",
			signKey.KeyTag(), signingTag)
	}
	anchor := dnssecvalidate.TrustAnchor{
		Zone: zoneName, KeyTag: signingTag, Alg: signNum, DNSKEY: signKey,
	}
	verdict := dnssecvalidate.ValidateResponse(w.msg, []dnssecvalidate.TrustAnchor{anchor}, time.Now().UTC())
	if !verdict.Secure() {
		t.Fatalf("an answer from the real signed zone should validate secure, got %s: %s",
			verdict.State, verdict.Reason)
	}

	// Tampering with the delivered answer must flip it to bogus: the verdict is
	// bound to the data, not to the fact that a signature was present.
	tampered := w.msg.Copy()
	for _, rr := range tampered.Answer {
		if a, ok := rr.(*dns.A); ok {
			a.A = []byte{203, 0, 113, 200}
			break
		}
	}
	if v := dnssecvalidate.ValidateResponse(tampered,
		[]dnssecvalidate.TrustAnchor{anchor}, time.Now().UTC()); !v.Bogus() {
		t.Fatalf("tampered data from the signed zone must be bogus, got %s", v.State)
	}
}

// algNumber maps the stored algorithm name to its DNSSEC number.
func algNumber(t *testing.T, name string) uint8 {
	t.Helper()
	switch name {
	case "ECDSAP256SHA256":
		return dns.ECDSAP256SHA256
	case "ECDSAP384SHA384":
		return dns.ECDSAP384SHA384
	case "RSASHA256":
		return dns.RSASHA256
	}
	t.Fatalf("unexpected algorithm %q", name)
	return 0
}
