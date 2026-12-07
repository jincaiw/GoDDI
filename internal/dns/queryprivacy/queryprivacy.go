// Package queryprivacy redacts DNS query logs before they leave the process.
//
// T017: a query log is a record of what every host on the network asked for. In
// full it names the client, the port it used and the name it looked up, which
// together identify a person as surely as a browsing history does. An operator
// needs enough of it to answer "is this name resolving" and "who is asking",
// and no more than that by default.
package queryprivacy

import (
	"fmt"
	"net"
	"strings"
)

// Policy says how much of a query log entry survives.
type Policy struct {
	// MaskClientIP truncates the client address to its network prefix. A /24
	// for IPv4 and a /48 for IPv6 are the smallest prefixes that still let an
	// operator identify a subnet, which is the question a query log is usually
	// answering.
	MaskClientIP bool
	// DropClientPort removes the ephemeral port. It carries no diagnostic
	// value and narrows the client down further.
	DropClientPort bool
	// HideQueryName replaces the queried name with its registrable shape. It is
	// off by default because a query log without names is not much use, but an
	// operator handling a privacy complaint can turn it on.
	HideQueryName bool
}

// Default is the policy applied when nothing is configured: enough to diagnose,
// not enough to profile.
func Default() Policy {
	return Policy{MaskClientIP: true, DropClientPort: true}
}

// None keeps everything, for an operator who has decided the full log is
// acceptable on their network.
func None() Policy { return Policy{} }

// Redact applies the policy to one entry's identifying fields.
func (p Policy) Redact(clientIP string, clientPort int, queryName string) (string, int, string) {
	if p.MaskClientIP {
		clientIP = maskIP(clientIP)
	}
	if p.DropClientPort {
		clientPort = 0
	}
	if p.HideQueryName {
		queryName = maskName(queryName)
	}
	return clientIP, clientPort, queryName
}

// maskIP truncates an address to its network prefix. An address that does not
// parse is returned as "invalid" rather than passed through: a malformed value
// in a log is not a reason to keep an identifier.
func maskIP(s string) string {
	ip := net.ParseIP(strings.TrimSpace(s))
	if ip == nil {
		return "invalid"
	}
	if v4 := ip.To4(); v4 != nil {
		masked := v4.Mask(net.CIDRMask(24, 32))
		return masked.String()
	}
	masked := ip.Mask(net.CIDRMask(48, 128))
	return masked.String()
}

// maskName keeps only the last two labels, which is the registrable shape. A
// two-label name is already that shape and is returned as-is; a single-label
// name is replaced entirely, because it carries no hierarchy to keep and is
// usually a local hostname that identifies a machine.
func maskName(name string) string {
	trimmed := strings.TrimSuffix(strings.TrimSpace(name), ".")
	if trimmed == "" {
		return ""
	}
	labels := strings.Split(trimmed, ".")
	switch len(labels) {
	case 1:
		return "redacted"
	case 2:
		return trimmed
	default:
		return fmt.Sprintf("*.%s.%s", labels[len(labels)-2], labels[len(labels)-1])
	}
}
