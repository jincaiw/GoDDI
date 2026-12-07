// Package optioncodec validates configured DHCP options before they become
// policy. The manager used to accept a code and any string; that let an
// operator configure a v6 code in a v4 scope, exceed the one-byte v4 length,
// or override fields the server itself owns. Those are refusals, not warnings.
package optioncodec

import (
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
)

// Family is the DHCP option family. Codes overlap between families: v4 code 1
// is the subnet mask, while v6 code 1 is a client identifier, so "code only"
// is not an identity.
type Family int

const (
	Family4 Family = 4
	Family6 Family = 6
)

// Level is where an option was configured. Lower numbers are more specific.
type Level int

const (
	LevelReservation Level = iota
	LevelClientClass
	LevelScope
	LevelGlobal
)

// Errors are sentinels so callers can map a refusal to the right response.
var (
	ErrInvalidCode     = errors.New("invalid DHCP option code")
	ErrInvalidLength   = errors.New("invalid DHCP option value length")
	ErrReserved        = errors.New("reserved DHCP option may not be configured")
	ErrFamilyMismatch  = errors.New("DHCP option family mismatch")
	ErrDuplicateLevel  = errors.New("duplicate option at one level")
	ErrInvalidPriority = errors.New("invalid option priority")
)

// Max lengths on the wire. A v4 option's length is one octet; a v6 option's is
// two. Values that cannot fit are refused rather than truncated.
const (
	MaxV4ValueBytes = 255
	MaxV6ValueBytes = 65535
)

// Definition describes a code the operator is allowed to configure.
type Definition struct {
	Code    int
	Kind    string // "ipv4-list", "ipv6-list", "hex", "text", "uint32"
	MaxLen  int
	Allowed bool
}

// v4Definitions lists the configurable v4 codes. Codes 51, 54, 58 and 59 are
// server-owned: lease time and timers come from the commitment, and the server
// identifier comes from the verified ingress -- an operator must not spoof it.
var v4Definitions = map[int]Definition{
	1:   {Code: 1, Kind: "ipv4", MaxLen: 4, Allowed: true},
	3:   {Code: 3, Kind: "ipv4-list", MaxLen: 255, Allowed: true},
	6:   {Code: 6, Kind: "ipv4-list", MaxLen: 255, Allowed: true},
	12:  {Code: 12, Kind: "text", MaxLen: 255, Allowed: true},
	15:  {Code: 15, Kind: "text", MaxLen: 255, Allowed: true},
	42:  {Code: 42, Kind: "ipv4-list", MaxLen: 255, Allowed: true},
	44:  {Code: 44, Kind: "ipv4-list", MaxLen: 255, Allowed: true},
	51:  {Code: 51, Kind: "uint32", MaxLen: 4},
	54:  {Code: 54, Kind: "ipv4", MaxLen: 4},
	58:  {Code: 58, Kind: "uint32", MaxLen: 4},
	59:  {Code: 59, Kind: "uint32", MaxLen: 4},
	66:  {Code: 66, Kind: "text", MaxLen: 255, Allowed: true},
	67:  {Code: 67, Kind: "text", MaxLen: 255, Allowed: true},
	81:  {Code: 81, Kind: "hex", MaxLen: 255, Allowed: true},
	119: {Code: 119, Kind: "text", MaxLen: 255, Allowed: true},
	121: {Code: 121, Kind: "hex", MaxLen: 255, Allowed: true},
	138: {Code: 138, Kind: "ipv4-list", MaxLen: 255, Allowed: true},
	150: {Code: 150, Kind: "ipv4", MaxLen: 4, Allowed: true},
}

// v6Definitions lists configurable v6 codes. IA_NA, IA_PD, status, server ID,
// relay and DUID options are server-owned, not operator configuration.
var v6Definitions = map[int]Definition{
	6:  {Code: 6, Kind: "uint16-list", MaxLen: 65535, Allowed: true},
	23: {Code: 23, Kind: "ipv6-list", MaxLen: 65535, Allowed: true},
	24: {Code: 24, Kind: "text", MaxLen: 65535, Allowed: true},
	39: {Code: 39, Kind: "text", MaxLen: 65535, Allowed: true},
	1:  {Code: 1, Kind: "hex", MaxLen: 65535},
	2:  {Code: 2, Kind: "hex", MaxLen: 65535},
	3:  {Code: 3, Kind: "hex", MaxLen: 65535},
	5:  {Code: 5, Kind: "hex", MaxLen: 65535},
	12: {Code: 12, Kind: "hex", MaxLen: 65535},
	13: {Code: 13, Kind: "hex", MaxLen: 65535},
	25: {Code: 25, Kind: "hex", MaxLen: 65535},
	26: {Code: 26, Kind: "hex", MaxLen: 65535},
}

// DefinitionFor returns a code's definition in a family.
func DefinitionFor(family Family, code int) (Definition, bool) {
	if family == Family4 {
		d, ok := v4Definitions[code]
		return d, ok
	}
	d, ok := v6Definitions[code]
	return d, ok
}

// ParseLevel accepts the operator-facing priority names. "client_class" is a
// class decision and must be distinguished from a literal scope option, even
// though both are stored on a scope.
func ParseLevel(s string) (Level, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "reservation":
		return LevelReservation, nil
	case "client_class":
		return LevelClientClass, nil
	case "scope", "":
		return LevelScope, nil
	case "global":
		return LevelGlobal, nil
	default:
		return 0, fmt.Errorf("%w: %q", ErrInvalidPriority, s)
	}
}

// Entry is one configured option with its level and target.
type Entry struct {
	Family Family
	Code   int
	Value  string
	Level  Level
	Target string
}

// Validate checks code, length, encoding and reserved-field rules.
func Validate(e Entry) error {
	limit := MaxV4ValueBytes
	if e.Family == Family6 {
		limit = MaxV6ValueBytes
	} else if e.Family != Family4 {
		return fmt.Errorf("%w: family %d", ErrInvalidCode, e.Family)
	}
	minCode, maxCode := 1, 254
	if e.Family == Family6 {
		maxCode = 65535
	}
	if e.Code < minCode || e.Code > maxCode {
		return fmt.Errorf("%w: code %d is outside %d..%d for family %d",
			ErrInvalidCode, e.Code, minCode, maxCode, e.Family)
	}

	def, ok := DefinitionFor(e.Family, e.Code)
	if !ok {
		return fmt.Errorf("%w: family %d code %d is not a configurable option",
			ErrInvalidCode, e.Family, e.Code)
	}
	if !def.Allowed {
		return fmt.Errorf("%w: family %d code %d is owned by the server",
			ErrReserved, e.Family, e.Code)
	}
	if e.Value == "" {
		return fmt.Errorf("%w: empty value", ErrInvalidLength)
	}
	if len(e.Value) > limit || len(e.Value) > def.MaxLen {
		return fmt.Errorf("%w: value is %d bytes, limit %d", ErrInvalidLength, len(e.Value), def.MaxLen)
	}

	switch def.Kind {
	case "ipv4", "ipv4-list":
		for _, part := range strings.Split(e.Value, ",") {
			ip, err := netip.ParseAddr(strings.TrimSpace(part))
			if err != nil || !ip.Is4() {
				return fmt.Errorf("%w: %q is not IPv4", ErrFamilyMismatch, part)
			}
			if def.Kind == "ipv4" && strings.Contains(e.Value, ",") {
				return fmt.Errorf("%w: code %d takes one address", ErrInvalidLength, e.Code)
			}
		}
	case "ipv6", "ipv6-list":
		for _, part := range strings.Split(e.Value, ",") {
			ip, err := netip.ParseAddr(strings.TrimSpace(part))
			if err != nil || !ip.Is6() || ip.Is4In6() {
				return fmt.Errorf("%w: %q is not IPv6", ErrFamilyMismatch, part)
			}
		}
	case "uint16-list":
		for _, part := range strings.Split(e.Value, ",") {
			if _, err := strconv.ParseUint(strings.TrimSpace(part), 10, 16); err != nil {
				return fmt.Errorf("%w: %q is not a uint16", ErrInvalidLength, part)
			}
		}
	case "uint32":
		if _, err := strconv.ParseUint(e.Value, 10, 32); err != nil {
			return fmt.Errorf("%w: %q is not a uint32", ErrInvalidLength, e.Value)
		}
	case "hex":
		if _, err := hex.DecodeString(strings.TrimPrefix(e.Value, "0x")); err != nil {
			return fmt.Errorf("%w: invalid hex %q", ErrInvalidLength, e.Value)
		}
	case "text":
		// Length was already bounded; text is opaque.
	}
	return nil
}

// ValidateAll rejects two entries at the same level, target and code. It also
// validates each entry. A duplicate is a configuration error: picking one by
// insertion order would make the answer depend on how rows were written.
func ValidateAll(entries []Entry) error {
	for _, e := range entries {
		if err := Validate(e); err != nil {
			return err
		}
	}
	seen := map[string]bool{}
	for _, e := range entries {
		key := fmt.Sprintf("%d|%d|%d|%s", e.Family, e.Level, e.Code, e.Target)
		if seen[key] {
			return fmt.Errorf("%w: family %d level %d code %d target %s",
				ErrDuplicateLevel, e.Family, e.Level, e.Code, e.Target)
		}
		seen[key] = true
	}
	return nil
}

// Resolve applies options from least to most specific and returns the winning
// value for each code. It is deterministic regardless of input order.
func Resolve(entries []Entry) (map[int]string, error) {
	if err := ValidateAll(entries); err != nil {
		return nil, err
	}
	out := make(map[int]string, len(entries))
	ordered := append([]Entry(nil), entries...)
	// Apply least specific first so the most specific value is written last
	// and wins. LevelReservation is 0, so this is a descending sort.
	for i := 1; i < len(ordered); i++ {
		for j := i; j > 0 && ordered[j-1].Level < ordered[j].Level; j-- {
			ordered[j-1], ordered[j] = ordered[j], ordered[j-1]
		}
	}
	for _, e := range ordered {
		out[e.Code] = e.Value
	}
	return out, nil
}

// WireLength returns the encoded value length, which must fit in the option's
// one-byte (v4) or two-byte (v6) length field.
func WireLength(e Entry) (int, error) {
	if err := Validate(e); err != nil {
		return 0, err
	}
	def, _ := DefinitionFor(e.Family, e.Code)
	switch def.Kind {
	case "ipv4", "ipv6":
		return 16, nil
	case "ipv4-list", "ipv6-list":
		parts := strings.Split(e.Value, ",")
		if e.Family == Family4 {
			return len(parts) * 4, nil
		}
		return len(parts) * 16, nil
	case "uint16-list":
		return len(strings.Split(e.Value, ",")) * 2, nil
	case "uint32":
		return 4, nil
	case "hex":
		return len(strings.TrimPrefix(e.Value, "0x")) / 2, nil
	default:
		return len(e.Value), nil
	}
}
