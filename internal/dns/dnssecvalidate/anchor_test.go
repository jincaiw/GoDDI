package dnssecvalidate

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"encoding/base64"
	"fmt"
	"testing"

	"github.com/miekg/dns"
)

// A valid anchor built from a real generated key: the tag in the spec must be
// the tag the key actually has, which is the check the parser runs.
func validAnchorSpec(t *testing.T) string {
	t.Helper()
	key := &dns.DNSKEY{
		Hdr:   dns.RR_Header{Name: "example.test.", Rrtype: dns.TypeDNSKEY, Class: dns.ClassINET, Ttl: 3600},
		Flags: 257, Protocol: 3, Algorithm: dns.ECDSAP256SHA256,
	}
	gen, err := key.Generate(256)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	priv := gen.(crypto.Signer)
	pk := priv.Public()
	ec, ok := pk.(*ecdsa.PublicKey)
	if !ok {
		t.Fatalf("generated key is %T", pk)
	}
	raw := elliptic.Marshal(ec, ec.X, ec.Y)[1:]
	key.PublicKey = base64.StdEncoding.EncodeToString(raw)
	return fmt.Sprintf("example.test.|%d|13|%s", key.KeyTag(), key.PublicKey)
}

func TestParseTrustAnchorAcceptsAWellFormedSpec(t *testing.T) {
	spec := validAnchorSpec(t)
	a, err := ParseTrustAnchor(spec)
	if err != nil {
		t.Fatalf("a well-formed anchor was refused: %v", err)
	}
	if a.Zone != "example.test." {
		t.Fatalf("zone = %q, want the trailing dot added", a.Zone)
	}
	// The tag is whatever the generated key has; the parser's own cross-check
	// (tag matches key) is what proves it, not a magic constant here.
	if a.KeyTag == 0 {
		t.Fatal("key tag = 0")
	}
	if a.Alg != 13 {
		t.Fatalf("algorithm = %d", a.Alg)
	}
	if a.DNSKEY == nil || a.DNSKEY.PublicKey == "" {
		t.Fatal("the DNSKEY was not built from the public key")
	}
}

func TestParseTrustAnchorRefusesEveryMalformedShape(t *testing.T) {
	cases := []struct {
		name  string
		spec  string
		claim string
	}{
		{"wrong field count", "example.test.|55563|13", "three fields"},
		{"empty zone", "|55563|13|c2VjcmV0", "no zone"},
		{"non-numeric tag", "example.test.|abc|13|c2VjcmV0", "a tag that is not a number"},
		{"tag out of range", "example.test.|70000|13|c2VjcmV0", "a tag above 65535"},
		{"non-numeric algorithm", "example.test.|55563|abc|c2VjcmV0", "an algorithm that is not a number"},
		{"empty key", "example.test.|55563|13|", "no public key"},
		{"tag and key mismatch", "example.test.|10001|13|c2VjcmV0LWtleS1mb3ItaW50ZXJvcC10ZXN0aW5nLTEyMzQ1Ng==", "a tag that belongs to another key"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseTrustAnchor(tc.spec)
			if err == nil {
				t.Fatalf("%s was accepted; want a refusal (%s)", tc.spec, tc.claim)
			}
		})
	}
}

func TestParseTrustAnchorsSkipsEmptyEntriesAndFailsOnTheFirstMalformed(t *testing.T) {
	if anchors, err := ParseTrustAnchors([]string{"", "  "}); err != nil || len(anchors) != 0 {
		t.Fatalf("blank entries should be ignored, got %v err=%v", anchors, err)
	}
	if _, err := ParseTrustAnchors([]string{validAnchorSpec(t), "broken"}); err == nil {
		t.Fatal("a malformed entry was skipped; parsing must fail rather than silently drop an anchor")
	}
}
