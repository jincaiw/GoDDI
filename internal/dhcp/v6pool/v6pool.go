// Package v6pool validates IPv6 DHCP pools.
//
// The IPv4 scope plan (internal/ipam/subnet.UsableHostRange) is the author of
// "which addresses may a subnet hand out", and it refuses IPv6 on purpose --
// see ADR-0015. IPv6 pools are therefore a separate resource with their own
// rules, and this package is the one place those rules live.
//
// The rules come from SPEC §3.2 L134:
//
//   - kind=address is IA_NA, kind=prefix_delegation is IA_PD;
//   - an IA_PD pool's start/end are the aligned first and last delegatable
//     prefix bases inside one parent prefix;
//   - delegatedPrefixLength is required for IA_PD, must be greater than the
//     parent prefix length and at most 128;
//   - an address pool must not carry delegatedPrefixLength;
//   - a new v6 binding's valid lifetime is leaseSeconds and its preferred
//     lifetime defaults to floor(valid*0.8), with 0 <= preferred <= valid.
package v6pool

import (
	"errors"
	"fmt"
	"math/big"
	"net/netip"
)

// Kind distinguishes an IA_NA address pool from an IA_PD prefix pool.
type Kind string

const (
	// KindAddress is an IA_NA pool: it hands out single addresses.
	KindAddress Kind = "address"
	// KindPrefixDelegation is an IA_PD pool: it hands out whole prefixes.
	KindPrefixDelegation Kind = "prefix_delegation"
)

// Errors returned by Validate and ValidateAll. They are sentinels because a
// caller has to be able to tell "this pool is illegal" from "this pool
// overlaps another one", and both are refusals rather than server faults.
var (
	ErrNotIPv6                  = errors.New("pool is not IPv6")
	ErrUnknownKind              = errors.New("unknown pool kind")
	ErrDelegatedLengthOnAddress = errors.New("an address pool must not set delegatedPrefixLength")
	ErrDelegatedLengthRequired  = errors.New("a prefix_delegation pool requires delegatedPrefixLength")
	ErrDelegatedLengthNotLonger = errors.New("delegatedPrefixLength must be greater than the parent prefix length")
	ErrDelegatedLengthTooLong   = errors.New("delegatedPrefixLength must not exceed 128")
	ErrUnalignedPrefix          = errors.New("pool boundary is not aligned to delegatedPrefixLength")
	ErrOutsideParent            = errors.New("pool boundary is not inside the parent prefix")
	ErrStartAfterEnd            = errors.New("pool start is after its end")
	ErrRangeCrossesParentTail   = errors.New("the last delegated prefix would extend past the parent prefix")
	ErrLifetimeInvalid          = errors.New("v6 lifetimes must satisfy 0 <= preferred <= valid")
	ErrOverlap                  = errors.New("pools overlap")
)

// Pool is an IPv6 DHCP pool as the operator declares it.
// Range is an inclusive address interval. For a delegated pool both ends are
// aligned prefix bases and the claim covers the tail of the last prefix.
type Range struct {
	Lo netip.Addr
	Hi netip.Addr
}

// Pool is an IPv6 DHCP pool as the operator declares it.
type Pool struct {
	ID         string
	ScopeID    string
	Subnet     netip.Prefix
	Kind       Kind
	Parent     netip.Prefix
	Start      netip.Addr
	End        netip.Addr
	Delegated  int
	ValidSecs  int
	PreferredS int
	Exclusions []Range
}

// maxBits is the width of an IPv6 address.
const maxBits = 128

// Validate reports the first rule a single pool breaks.
//
// A pool that fails validation must not be published at all: a partially
// accepted pool would hand out addresses the operator never approved.
func Validate(p Pool) error {
	if !p.Start.Is6() || !p.End.Is6() || !p.Parent.Addr().Is6() {
		return ErrNotIPv6
	}
	if p.Parent.Addr().Is4In6() || p.Start.Is4In6() || p.End.Is4In6() {
		return ErrNotIPv6
	}

	switch p.Kind {
	case KindAddress:
		if p.Delegated != 0 {
			return fmt.Errorf("%w: %d", ErrDelegatedLengthOnAddress, p.Delegated)
		}
	case KindPrefixDelegation:
		if p.Delegated == 0 {
			return ErrDelegatedLengthRequired
		}
		if p.Delegated > maxBits {
			return fmt.Errorf("%w: %d", ErrDelegatedLengthTooLong, p.Delegated)
		}
		if p.Delegated <= p.Parent.Bits() {
			return fmt.Errorf("%w: delegated %d, parent %d",
				ErrDelegatedLengthNotLonger, p.Delegated, p.Parent.Bits())
		}
	default:
		return fmt.Errorf("%w: %q", ErrUnknownKind, p.Kind)
	}

	// A pool that crosses the declared subnet is a wrong draft, not a pool
	// the server may silently narrow to whatever fits.
	if p.Subnet.IsValid() && (!p.Subnet.Contains(p.Start) || !p.Subnet.Contains(p.End)) {
		return fmt.Errorf("%w: start %s end %s subnet %s",
			ErrOutsideParent, p.Start, p.End, p.Subnet)
	}
	if !p.Parent.Contains(p.Start) || !p.Parent.Contains(p.End) {
		return fmt.Errorf("%w: start %s end %s parent %s",
			ErrOutsideParent, p.Start, p.End, p.Parent)
	}
	if compareAddr(p.Start, p.End) > 0 {
		return fmt.Errorf("%w: %s > %s", ErrStartAfterEnd, p.Start, p.End)
	}

	if p.Kind == KindPrefixDelegation {
		// Start and end name the bases of whole delegatable prefixes, so both
		// must sit on the delegation boundary. An unaligned boundary would make
		// the server hand out a prefix the parent does not cleanly contain.
		if !aligned(p.Start, p.Delegated) || !aligned(p.End, p.Delegated) {
			return fmt.Errorf("%w: start %s end %s delegated %d",
				ErrUnalignedPrefix, p.Start, p.End, p.Delegated)
		}
		// The range covers through the tail of the last prefix, so the last
		// prefix must still end inside the parent.
		last := lastAddrOfPrefix(p.End, p.Delegated)
		if !p.Parent.Contains(last) {
			return fmt.Errorf("%w: last prefix of %s/%d ends at %s, outside %s",
				ErrRangeCrossesParentTail, p.End, p.Delegated, last, p.Parent)
		}
	}

	for i, ex := range p.Exclusions {
		if !ex.Lo.IsValid() || !ex.Hi.IsValid() {
			return fmt.Errorf("%w: exclusion %d has no address", ErrUnalignedPrefix, i)
		}
		if !p.Parent.Contains(ex.Lo) || !p.Parent.Contains(ex.Hi) ||
			compareAddr(ex.Lo, p.Start) < 0 || compareAddr(ex.Hi, p.End) > 0 {
			return fmt.Errorf("%w: exclusion %d is outside pool %s", ErrOutsideParent, i, p.ID)
		}
		if compareAddr(ex.Lo, ex.Hi) > 0 {
			return fmt.Errorf("%w: exclusion %d start is after its end", ErrStartAfterEnd, i)
		}
		if p.Kind == KindPrefixDelegation &&
			(!aligned(ex.Lo, p.Delegated) || !aligned(ex.Hi, p.Delegated)) {
			return fmt.Errorf("%w: exclusion %d is not aligned to delegated %d",
				ErrUnalignedPrefix, i, p.Delegated)
		}
		for j := i + 1; j < len(p.Exclusions); j++ {
			other := p.Exclusions[j]
			if compareAddr(ex.Lo, other.Hi) <= 0 && compareAddr(other.Lo, ex.Hi) <= 0 {
				return fmt.Errorf("%w: exclusions %d and %d overlap", ErrOverlap, i, j)
			}
		}
	}

	return validateLifetimes(p)
}

// validateLifetimes enforces the v6 lifetime rule. Unlike v4, a v6 binding
// carries two lifetimes, and a preferred lifetime longer than the valid one is
// a contradiction the client would have to resolve.
func validateLifetimes(p Pool) error {
	if p.ValidSecs < 0 || p.PreferredS < 0 || p.PreferredS > p.ValidSecs {
		return fmt.Errorf("%w: valid=%d preferred=%d",
			ErrLifetimeInvalid, p.ValidSecs, p.PreferredS)
	}
	return nil
}

// PreferredFor returns the default preferred lifetime for a valid lifetime:
// floor(valid * 0.8). The result never exceeds valid, so the default can never
// itself produce an invalid binding.
func PreferredFor(validSecs int) int {
	if validSecs <= 0 {
		return 0
	}
	return validSecs * 8 / 10
}

// ValidateAll checks every pool and then every pair for overlap.
//
// The overlap rule is the one that protects a client: two pools that both claim
// the same address or the same prefix would let two clients be told they own
// the same thing. Pools of different kinds are compared in the same address
// space, so an IA_NA address inside an IA_PD prefix is an overlap too.
func ValidateAll(pools []Pool) error {
	for _, p := range pools {
		if err := Validate(p); err != nil {
			return fmt.Errorf("pool %s: %w", p.ID, err)
		}
	}
	for i := 0; i < len(pools); i++ {
		for j := i + 1; j < len(pools); j++ {
			if pools[i].Subnet.IsValid() && pools[j].Subnet.IsValid() &&
				pools[i].Subnet != pools[j].Subnet && Overlaps(pools[i], pools[j]) {
				// A pool may not reach into another subnet, even when the
				// address interval itself is disjoint from that subnet's pool.
				return fmt.Errorf("pool %s and pool %s use different subnets but overlap",
					pools[i].ID, pools[j].ID)
			}
			if Overlaps(pools[i], pools[j]) {
				return fmt.Errorf("%w: pool %s and pool %s", ErrOverlap, pools[i].ID, pools[j].ID)
			}
		}
	}
	return nil
}

// Overlaps reports whether two pools claim any common address.
//
// Both pools are widened to their full claim: an IA_NA pool claims exactly its
// address range, and an IA_PD pool claims each delegated prefix through its
// tail. SPEC L130 requires that any intersection of an IA_PD claim be blocked.
func Overlaps(a, b Pool) bool {
	if a.Parent.Addr().Is4() || b.Parent.Addr().Is4() {
		return false
	}
	aLo, aHi := claim(a)
	bLo, bHi := claim(b)
	return compareAddr(aLo, bHi) <= 0 && compareAddr(bLo, aHi) <= 0
}

// claim returns the inclusive address interval a pool occupies.
func claim(p Pool) (netip.Addr, netip.Addr) {
	if p.Kind == KindPrefixDelegation && p.Delegated > 0 && p.Delegated <= maxBits {
		return p.Start, lastAddrOfPrefix(p.End, p.Delegated)
	}
	return p.Start, p.End
}

// aligned reports whether addr is the base of a prefix of the given length.
func aligned(addr netip.Addr, bits int) bool {
	if bits <= 0 || bits > maxBits {
		return false
	}
	return new(big.Int).And(addrInt(addr), hostMask(bits)).Sign() == 0
}

// lastAddrOfPrefix returns the highest address inside the prefix of length bits
// whose base is addr.
func lastAddrOfPrefix(addr netip.Addr, bits int) netip.Addr {
	if bits <= 0 || bits > maxBits {
		return addr
	}
	full := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), uint(maxBits)), big.NewInt(1))
	last := new(big.Int).Or(addrInt(addr), new(big.Int).And(full, hostMask(bits)))
	return intAddr(last)
}

// hostMask returns the mask of the host part of an IPv6 address for a prefix
// length of bits: the low (128-bits) bits set, the high bits clear.
func hostMask(bits int) *big.Int {
	full := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), uint(maxBits)), big.NewInt(1))
	// The network part is the top `bits` bits, i.e. full minus the low
	// (maxBits-bits) bits.
	host := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), uint(maxBits-bits)), big.NewInt(1))
	return new(big.Int).And(full, host)
}

// addrInt converts an address to its big-endian integer value.
func addrInt(addr netip.Addr) *big.Int {
	b := addr.As16()
	return new(big.Int).SetBytes(b[:])
}

// intAddr converts an integer value back to an IPv6 address.
func intAddr(v *big.Int) netip.Addr {
	var b [16]byte
	v.FillBytes(b[:])
	return netip.AddrFrom16(b)
}

// compareAddr orders two IPv6 addresses.
func compareAddr(a, b netip.Addr) int {
	return addrInt(a).Cmp(addrInt(b))
}
