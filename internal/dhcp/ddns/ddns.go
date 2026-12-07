// Package ddns decides who owns a DHCP-to-DNS update.
//
// R11-023 requires three modes rather than a boolean: "disabled" publishes
// nothing, "server" makes the server responsible for A/AAAA and PTR, and
// "negotiated" follows the client's FQDN option (v4 option 81 / v6 option 39)
// but only inside an operator-approved suffix. A client cannot claim a zone
// merely by writing a name into a packet.
package ddns

import (
	"errors"
	"fmt"
	"strings"
)

// Mode is the scope's configured DDNS responsibility.
type Mode string

const (
	ModeDisabled   Mode = "disabled"
	ModeServer     Mode = "server"
	ModeNegotiated Mode = "negotiated"
)

// Responsibility says which side writes which record.
type Responsibility struct {
	A     bool
	PTR   bool
	Owner string // "server" or "client"
	Why   string
}

// Errors are refusals, not warnings: a name outside the approved suffix is a
// configuration/packet violation and must not become a DNS record.
var (
	ErrInvalidMode  = errors.New("invalid DDNS mode")
	ErrInvalidFQDN  = errors.New("invalid client FQDN")
	ErrSuffixDenied = errors.New("FQDN is outside the approved suffixes")
	ErrNoSuffix     = errors.New("negotiated mode needs an approved suffix")
)

// ParseMode accepts only the three contract values.
func ParseMode(s string) (Mode, error) {
	m := Mode(strings.ToLower(strings.TrimSpace(s)))
	switch m {
	case ModeDisabled, ModeServer, ModeNegotiated:
		return m, nil
	default:
		return "", fmt.Errorf("%w: %q", ErrInvalidMode, s)
	}
}

// Decide resolves responsibility from the configured mode, the approved
// suffixes and the client's requested FQDN.
func Decide(mode Mode, suffixes []string, requestedFQDN string) (Responsibility, error) {
	switch mode {
	case ModeDisabled:
		return Responsibility{Owner: "none", Why: "ddns disabled"}, nil
	case ModeServer:
		return Responsibility{A: true, PTR: true, Owner: "server", Why: "server mode"}, nil
	case ModeNegotiated:
		if len(suffixes) == 0 {
			return Responsibility{}, ErrNoSuffix
		}
		fqdn := strings.TrimSuffix(strings.TrimSpace(requestedFQDN), ".")
		if !validFQDN(fqdn) {
			return Responsibility{}, fmt.Errorf("%w: %q", ErrInvalidFQDN, requestedFQDN)
		}
		if !allowed(fqdn, suffixes) {
			return Responsibility{}, fmt.Errorf("%w: %q", ErrSuffixDenied, fqdn)
		}
		// The client named the A record; the server still owns the matching
		// PTR so a reverse name cannot be claimed by whoever last sent a
		// packet with that FQDN.
		return Responsibility{A: true, PTR: true, Owner: "client", Why: "negotiated FQDN"}, nil
	default:
		return Responsibility{}, fmt.Errorf("%w: %q", ErrInvalidMode, mode)
	}
}

// allowed reports whether a name ends with one of the approved suffixes. A
// suffix must match a whole label boundary: "example.test" must not accept
// "notexample.test".
func allowed(fqdn string, suffixes []string) bool {
	for _, suffix := range suffixes {
		s := strings.TrimSuffix(strings.TrimSpace(strings.ToLower(suffix)), ".")
		if s == "" {
			continue
		}
		if strings.EqualFold(fqdn, s) || strings.HasSuffix(strings.ToLower(fqdn), "."+s) {
			return true
		}
	}
	return false
}

func validFQDN(s string) bool {
	if s == "" || len(s) > 253 {
		return false
	}
	labels := strings.Split(s, ".")
	if len(labels) < 2 {
		return false
	}
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
		for i, r := range label {
			ok := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
				(r >= '0' && r <= '9') || r == '-'
			if !ok || (i == 0 && r == '-') || (i == len(label)-1 && r == '-') {
				return false
			}
		}
	}
	return true
}
