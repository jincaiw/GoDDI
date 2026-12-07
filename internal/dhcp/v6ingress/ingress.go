// Package v6ingress maps an externally verified DHCPv6 socket tuple to one
// pool. It never reads a client-supplied claim as authority: the client can
// choose its DUID, its IAID, and the options it sends, so none of those may
// select a pool.
//
// A match must be unique. When two rules both match, the answer is silence --
// guessing by configuration order is how two servers end up fighting over one
// client, and how a client in one VRF gets an address from another.
package v6ingress

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
)

var (
	// ErrInvalid means the rule table itself is ambiguous or malformed.
	ErrInvalid = errors.New("v6ingress: invalid or ambiguous rules")
	// ErrSilent means no unique rule matched and the server must answer nothing.
	ErrSilent = errors.New("v6ingress: no unique match")
)

// Rule maps one externally verified ingress location to a pool.
//
// Interface is the interface the packet arrived on. LinkAddress is the relay's
// link-address from Relay-Forward, or the wildcard address for a direct
// client. SourceCIDR is the trusted relay's actual socket source; for a direct
// client it must cover the wildcard address so only direct packets match.
type Rule struct {
	Interface   string
	LinkAddress netip.Prefix
	SourceCIDR  netip.Prefix
	PoolID      string
}

// Packet contains only facts the receiving layer got from the socket or from a
// verified relay header. No field may be filled from an untrusted client option.
type Packet struct {
	Interface   string
	LinkAddress netip.Addr
	Source      netip.Addr
}

// Table is a compiled set of rules.
type Table struct{ rules []Rule }

// Compile refuses a table with duplicate or ambiguous rules. Two rules are
// ambiguous when a single packet could match both: an exact rule is narrower
// than a CIDR, but "narrower" is not a reason to guess -- the operator has to
// make the rules disjoint.
func Compile(rules []Rule) (*Table, error) {
	if len(rules) == 0 {
		return nil, fmt.Errorf("%w: no rules", ErrInvalid)
	}
	for i, rule := range rules {
		if rule.Interface == "" || !rule.LinkAddress.IsValid() || !rule.SourceCIDR.IsValid() || rule.PoolID == "" {
			return nil, fmt.Errorf("%w: rule %d is incomplete", ErrInvalid, i)
		}
		for j := i + 1; j < len(rules); j++ {
			other := rules[j]
			if rule.Interface == other.Interface && overlaps(rule.LinkAddress, other.LinkAddress) &&
				overlaps(rule.SourceCIDR, other.SourceCIDR) {
				return nil, fmt.Errorf("%w: rules %d and %d can both match one packet", ErrInvalid, i, j)
			}
		}
	}
	copied := make([]Rule, len(rules))
	copy(copied, rules)
	return &Table{rules: copied}, nil
}

// Match returns the pool ID for a packet when exactly one rule matches.
func (t *Table) Match(p Packet) (string, error) {
	if t == nil || p.Interface == "" || !p.Source.IsValid() {
		return "", ErrSilent
	}
	found := ""
	for _, rule := range t.rules {
		if rule.Interface != p.Interface {
			continue
		}
		if !rule.LinkAddress.Contains(p.LinkAddress) || !rule.SourceCIDR.Contains(p.Source) {
			continue
		}
		if found != "" {
			// Ambiguity is not resolved by order. Silence is the only safe
			// answer: the operator must fix the rules.
			return "", ErrSilent
		}
		found = rule.PoolID
	}
	if found == "" {
		return "", ErrSilent
	}
	return found, nil
}

// overlaps reports whether two prefixes can contain the same address.
func overlaps(a, b netip.Prefix) bool {
	return a.Contains(b.Addr()) || b.Contains(a.Addr())
}

// Addr converts a net.IP to netip.Addr for the socket layer.
func Addr(ip net.IP) netip.Addr {
	a, ok := netip.AddrFromSlice(ip)
	if !ok {
		return netip.Addr{}
	}
	return a.Unmap()
}
