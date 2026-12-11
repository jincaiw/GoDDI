// Package dnssecvalidate turns a response into a validation verdict.
//
// The existing signer answers a yes/no question: "do the signatures verify".
// That is not the question a resolver has to answer. A resolver has to know
// which of three states it is in, because they lead to different answers:
//
//   - secure: a chain of trust reaches this RRset and the signatures are valid
//     and unexpired. The answer may carry AD.
//   - insecure: no chain of trust exists, so nothing can be verified and
//     nothing is claimed. The answer is served as-is with AD clear.
//   - bogus: a chain of trust exists and the data fails it -- a bad signature,
//     an expired one, or a missing one. The answer must not be served as if it
//     were good.
//
// Collapsing the last two into "not verified" is how a resolver ends up
// serving forged data with the AD bit set, which is the failure T011, T016,
// T110, R6-004, R6-006, R8-021 and R12-004 all exist to prevent.
package dnssecvalidate

import (
	"fmt"
	"strings"
	"time"

	"github.com/miekg/dns"
)

// State is the validation verdict for one RRset.
type State string

const (
	// StateSecure means a chain of trust reaches the data and it verifies.
	StateSecure State = "secure"
	// StateInsecure means no chain of trust exists. Nothing is claimed.
	StateInsecure State = "insecure"
	// StateBogus means a chain of trust exists and the data fails it.
	StateBogus State = "bogus"
)

// Result carries the verdict and why.
type Result struct {
	State  State
	Reason string
}

// Secure reports whether the data may be served with the AD bit.
func (r Result) Secure() bool { return r.State == StateSecure }

// Bogus reports whether a chain of trust exists and the data fails it. This is
// the only state that must not reach a client unmarked.
func (r Result) Bogus() bool { return r.State == StateBogus }

// TrustAnchor is a DNSKEY the resolver trusts a priori. Without one, nothing
// can be secure, and everything is insecure rather than bogus.
type TrustAnchor struct {
	Zone   string
	KeyTag uint16
	Alg    uint8
	DNSKEY *dns.DNSKEY
}

// SignaturesFor returns the RRSIGs in a section that cover a given type.
func SignaturesFor(rrs []dns.RR, covered uint16) []*dns.RRSIG {
	var out []*dns.RRSIG
	for _, rr := range rrs {
		if sig, ok := rr.(*dns.RRSIG); ok && sig.TypeCovered == covered {
			out = append(out, sig)
		}
	}
	return out
}

// RRsetsIn groups a section into RRsets by owner name and type.
func RRsetsIn(rrs []dns.RR) map[string][]dns.RR {
	out := map[string][]dns.RR{}
	for _, rr := range rrs {
		h := rr.Header()
		if h.Rrtype == dns.TypeRRSIG || h.Rrtype == dns.TypeNSEC || h.Rrtype == dns.TypeNSEC3 {
			continue
		}
		key := fmt.Sprintf("%s/%d", h.Name, h.Rrtype)
		out[key] = append(out[key], rr)
	}
	return out
}

// ValidateRRset classifies one RRset given the signatures that came with it and
// the trust anchors available.
//
// The order of the checks is the point. An expired signature is bogus even
// though it verifies cryptographically, because a signature is a statement
// about a window of time; an RRset with no signature at all is insecure rather
// than bogus, because there is nothing to contradict.
func ValidateRRset(rrset []dns.RR, sigs []*dns.RRSIG, anchors []TrustAnchor, now time.Time) Result {
	if len(rrset) == 0 {
		return Result{State: StateInsecure, Reason: "no records to validate"}
	}

	// Whether this RRset sits inside a zone the operator anchored changes what
	// "no signature" means. Under an anchored zone the data is supposed to be
	// signed, so an answer that arrives without signatures is not an unsigned
	// neighbour: it is data whose signatures were removed on the way here, and
	// serving it would defeat the whole point of validating. Outside an anchored
	// zone there is nothing to contradict, so unsigned stays insecure.
	belowAnchor := anchoredBelow(rrset[0].Header().Name, anchors)

	if len(anchors) == 0 {
		return Result{State: StateInsecure, Reason: "no trust anchor, so nothing can be verified"}
	}
	if len(sigs) == 0 {
		if belowAnchor {
			return Result{State: StateBogus, Reason: fmt.Sprintf(
				"no signature accompanies the RRset, and %s is below an anchored zone",
				rrset[0].Header().Name)}
		}
		return Result{State: StateInsecure, Reason: "no signature accompanies the RRset"}
	}

	// Every signature that covers this RRset is considered, not just the first.
	// An RRset legitimately carries several during a key rollover, and an
	// attacker can prepend a bogus one: judging only sigs[0] would let a single
	// prepended expired signature turn a secure answer into a refusal, and a
	// prepended untrusted one strip its AD. Any trusted signature that verifies
	// is proof; a trusted signature that does not hold is a failure only when
	// nothing else verifies.
	var trustedFailure string
	sawTrustedKey := false
	for _, sig := range sigs {
		key := findKey(anchors, sig)
		if key == nil {
			// A signature by a key we do not trust proves nothing and is not
			// evidence of forgery: the zone may be signed by a key our anchors
			// do not reach. Keep looking for one we do trust.
			continue
		}
		sawTrustedKey = true
		// Time first, and per-signature: an expired signature that verifies is
		// still not a valid statement, but another signature may be current.
		if !sig.ValidityPeriod(now) {
			trustedFailure = fmt.Sprintf("signature from a trusted key is outside its validity period: from %s to %s, now %s",
				dns.TimeToString(sig.Inception), dns.TimeToString(sig.Expiration),
				now.UTC().Format(time.RFC3339))
			continue
		}
		if err := sig.Verify(key, rrset); err != nil {
			trustedFailure = fmt.Sprintf("signature from a trusted key does not verify: %v", err)
			continue
		}
		return Result{State: StateSecure, Reason: "a trusted signature verifies"}
	}

	if trustedFailure != "" {
		// A key the operator trusts signed this, and the signature does not
		// hold: that is forged or tampered data, not an unverifiable zone.
		return Result{State: StateBogus, Reason: trustedFailure}
	}
	if belowAnchor && !sawTrustedKey {
		return Result{State: StateBogus, Reason: fmt.Sprintf(
			"no signature by a trusted key covers this RRset, and %s is below an anchored zone",
			rrset[0].Header().Name)}
	}
	// Signatures exist but none is from a key we trust, and the data is not in
	// an anchored zone: nothing is claimed, and nothing is contradicted.
	return Result{State: StateInsecure,
		Reason: "no signature from a trusted key covers this RRset"}
}

// anchoredBelow reports whether name equals or falls below one of the anchored
// zones. Comparison is case-insensitive and suffix-based on the wire names,
// which is how DNS delegation scopes a signature.
func anchoredBelow(name string, anchors []TrustAnchor) bool {
	owner := strings.ToLower(dns.Fqdn(name))
	for _, a := range anchors {
		if owner == a.Zone || strings.HasSuffix(owner, a.Zone) {
			return true
		}
	}
	return false
}

// ValidateResponse validates every RRset in a response's answer section and
// folds the verdicts into one state.
//
// The fold is deliberately pessimistic in one direction only: a single bogus
// RRset makes the whole response bogus, because serving it would present a
// forged record alongside genuine ones and the client cannot tell them apart.
// A response is secure only when every RRset is secure; one unsigned RRset is
// enough to make it insecure, since nothing about that data was proven.
//
// A response with no answer RRsets (NODATA, NXDOMAIN, or a referral) carries
// no data to validate, so it is reported insecure rather than secure: claiming
// secure would set AD on an answer nobody verified.
func ValidateResponse(resp *dns.Msg, anchors []TrustAnchor, now time.Time) Result {
	if resp == nil || len(resp.Answer) == 0 {
		// An empty answer is NXDOMAIN or NODATA. This build does not validate
		// NSEC/NSEC3 denial proofs, so an empty answer for a name below an
		// anchored zone cannot be distinguished from a forged denial-of-existence
		// -- the cheapest way to make a client believe a name is gone. Refuse
		// rather than serve a denial that was never proven.
		if resp != nil && len(resp.Question) > 0 && anchoredBelow(resp.Question[0].Name, anchors) {
			return Result{State: StateBogus, Reason: fmt.Sprintf(
				"denial of existence for %s cannot be verified below an anchored zone",
				resp.Question[0].Name)}
		}
		return Result{State: StateInsecure, Reason: "response carries no answer records to validate"}
	}
	rrsets := RRsetsIn(resp.Answer)
	secure := 0
	reasons := make([]string, 0, len(rrsets))
	for _, rrset := range rrsets {
		if len(rrset) == 0 {
			continue
		}
		// Match signatures by owner name AND type. Filtering by type alone
		// hands a signature to every RRset of that type in the message, so a
		// signed A record would appear to vouch for an unsigned A record that
		// happens to share the type -- the fold then reports secure for data
		// nobody signed.
		sigs := signaturesForRRset(resp.Answer, rrset)
		r := ValidateRRset(rrset, sigs, anchors, now)
		switch r.State {
		case StateBogus:
			return Result{
				State:  StateBogus,
				Reason: fmt.Sprintf("rrset %s is bogus: %s", rrset[0].Header().Name, r.Reason),
			}
		case StateSecure:
			secure++
		default:
			reasons = append(reasons, r.Reason)
		}
	}
	if secure == len(rrsets) && secure > 0 {
		return Result{State: StateSecure, Reason: "every rrset in the answer verifies against a trusted key"}
	}
	return Result{
		State:  StateInsecure,
		Reason: fmt.Sprintf("%d of %d rrsets verified: %s", secure, len(rrsets), strings.Join(reasons, "; ")),
	}
}

// signaturesForRRset returns the RRSIGs that cover exactly this RRset: same
// owner name (case-insensitively) and same covered type.
func signaturesForRRset(section []dns.RR, rrset []dns.RR) []*dns.RRSIG {
	if len(rrset) == 0 {
		return nil
	}
	owner := strings.ToLower(rrset[0].Header().Name)
	covered := rrset[0].Header().Rrtype
	var out []*dns.RRSIG
	for _, rr := range section {
		sig, ok := rr.(*dns.RRSIG)
		if !ok {
			continue
		}
		if sig.TypeCovered == covered && strings.ToLower(sig.Hdr.Name) == owner {
			out = append(out, sig)
		}
	}
	return out
}

func findKey(anchors []TrustAnchor, sig *dns.RRSIG) *dns.DNSKEY {
	for _, a := range anchors {
		if a.KeyTag == sig.KeyTag && a.Alg == sig.Algorithm {
			return a.DNSKEY
		}
	}
	return nil
}

// AnswerPolicy says what a resolver does with a verdict.
//
// The CD bit is the client's explicit "I know what I am doing, give me the data
// anyway". It is honoured, but it never makes the answer look validated: an
// unvalidated answer still goes out with AD clear, or a client would treat a
// debugging request as a security assertion.
type AnswerPolicy struct {
	CheckingDisabled bool
}

// Apply turns a verdict into the response adjustments a resolver must make.
func (p AnswerPolicy) Apply(resp *dns.Msg, r Result) (serve bool, rcode int) {
	if r.State == StateBogus && !p.CheckingDisabled {
		// A bogus answer is not served. SERVFAIL rather than NXDOMAIN, so a
		// resolver treats it as transient and tries another server instead of
		// caching a negative answer for a name that exists.
		return false, dns.RcodeServerFailure
	}
	// AD is set only for a verified secure answer. An insecure answer, and a
	// bogus one the client asked for despite the failure, both go out with AD
	// clear.
	if r.Secure() {
		resp.AuthenticatedData = true
	} else {
		resp.AuthenticatedData = false
	}
	return true, resp.Rcode
}
