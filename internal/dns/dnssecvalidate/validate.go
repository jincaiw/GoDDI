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
	if len(sigs) == 0 {
		// No signature is not a failure: an unsigned zone is legitimately
		// insecure. Claiming bogus here would break every unsigned domain.
		return Result{State: StateInsecure, Reason: "no signature accompanies the RRset"}
	}
	if len(anchors) == 0 {
		return Result{State: StateInsecure, Reason: "no trust anchor, so nothing can be verified"}
	}

	sig := sigs[0]
	// Time first. A signature that verifies but is outside its window is not a
	// valid statement, and checking it after the cryptography would let an
	// expired-but-well-formed signature through.
	if !sig.ValidityPeriod(now) {
		return Result{
			State: StateBogus,
			Reason: fmt.Sprintf("signature is outside its validity period: from %s to %s, now %s",
				dns.TimeToString(sig.Inception), dns.TimeToString(sig.Expiration),
				now.UTC().Format(time.RFC3339)),
		}
	}

	key := findKey(anchors, sig)
	if key == nil {
		// A signature by a key we do not trust is not proof of anything, but it
		// is also not evidence of forgery: the zone may simply be signed by a
		// key our anchors do not reach.
		return Result{
			State:  StateInsecure,
			Reason: fmt.Sprintf("no trusted key for tag %d algorithm %d", sig.KeyTag, sig.Algorithm),
		}
	}
	if err := sig.Verify(key, rrset); err != nil {
		return Result{State: StateBogus, Reason: fmt.Sprintf("signature does not verify: %v", err)}
	}
	return Result{State: StateSecure, Reason: "signature verifies against a trusted key"}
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
