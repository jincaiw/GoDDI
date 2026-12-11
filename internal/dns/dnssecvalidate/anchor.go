package dnssecvalidate

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/miekg/dns"
)

// ParseTrustAnchor reads one configured anchor.
//
// The format is "<zone>|<key tag>|<algorithm number>|<base64 public key>", the
// four fields a validating resolver needs to recognise a key out of band. It is
// deliberately not TOML, JSON or a DNSKEY presentation record: an anchor is a
// short line an operator pastes from their signer, and every extra syntax rule
// is another way to configure the wrong key.
//
// Parsing is strict. A malformed anchor must stop the deployment rather than be
// skipped, because a silently dropped anchor turns a validating resolver into
// one that verifies nothing while the operator believes it does.
func ParseTrustAnchor(spec string) (TrustAnchor, error) {
	parts := strings.Split(spec, "|")
	if len(parts) != 4 {
		return TrustAnchor{}, fmt.Errorf("trust anchor %q: want <zone>|<key tag>|<algorithm>|<base64 key>, got %d field(s)",
			spec, len(parts))
	}
	zone := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(parts[0]), "."))
	if zone == "" {
		return TrustAnchor{}, fmt.Errorf("trust anchor %q: the zone is empty", spec)
	}
	if _, ok := dns.IsDomainName(zone + "."); !ok {
		return TrustAnchor{}, fmt.Errorf("trust anchor %q: %q is not a domain name", spec, zone)
	}

	tag, err := strconv.ParseUint(strings.TrimSpace(parts[1]), 10, 16)
	if err != nil {
		return TrustAnchor{}, fmt.Errorf("trust anchor %q: key tag %q is not a 16-bit number", spec, parts[1])
	}
	alg, err := strconv.ParseUint(strings.TrimSpace(parts[2]), 10, 8)
	if err != nil {
		return TrustAnchor{}, fmt.Errorf("trust anchor %q: algorithm %q is not an 8-bit number", spec, parts[2])
	}
	pub := strings.TrimSpace(parts[3])
	if pub == "" {
		return TrustAnchor{}, fmt.Errorf("trust anchor %q: the public key is empty", spec)
	}

	// The tag is computed over the key with its role flags, so the same key
	// material yields a different tag as a KSK (257) than as a ZSK (256). A
	// deployed zone signs its data with the ZSK and publishes the KSK, and an
	// operator may anchor either, so both roles are tried -- but the tag still
	// has to match one of them, which is what keeps a mismatched paste from
	// quietly leaving the resolver unvalidating.
	makeKey := func(flags uint16) *dns.DNSKEY {
		return &dns.DNSKEY{
			Hdr: dns.RR_Header{
				Name: dns.Fqdn(zone), Rrtype: dns.TypeDNSKEY, Class: dns.ClassINET, Ttl: 3600,
			},
			Flags: flags, Protocol: 3, Algorithm: uint8(alg), PublicKey: pub,
		}
	}
	const (
		flagKSK = 257
		flagZSK = 256
	)
	var key *dns.DNSKEY
	for _, flags := range []uint16{flagKSK, flagZSK} {
		candidate := makeKey(flags)
		if candidate.KeyTag() == uint16(tag) {
			key = candidate
			break
		}
	}
	if key == nil {
		return TrustAnchor{}, fmt.Errorf(
			"trust anchor %q: the key material yields tag %d as a KSK and %d as a ZSK, neither is the %d given; the tag and the key do not belong together",
			spec, makeKey(flagKSK).KeyTag(), makeKey(flagZSK).KeyTag(), tag)
	}
	return TrustAnchor{
		Zone: dns.Fqdn(zone), KeyTag: uint16(tag), Alg: uint8(alg), DNSKEY: key,
	}, nil
}

// ParseTrustAnchors parses a configured list, failing on the first malformed
// entry.
func ParseTrustAnchors(specs []string) ([]TrustAnchor, error) {
	out := make([]TrustAnchor, 0, len(specs))
	for _, spec := range specs {
		if strings.TrimSpace(spec) == "" {
			continue
		}
		a, err := ParseTrustAnchor(spec)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}
