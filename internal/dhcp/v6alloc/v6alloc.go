// Package v6alloc picks the next free IPv6 address or prefix from a pool.
//
// It is deliberately storage-free: a caller hands it the pool and the set of
// ranges already taken, and it answers which candidate comes next. An IPv6 pool
// can be astronomically large -- a /64 holds 2^64 addresses -- so nothing here
// may enumerate its members. Everything is interval arithmetic on 128-bit
// integers, which is what makes a /64 pool cost the same as a /120.
package v6alloc

import (
	"errors"
	"fmt"
	"math/big"
	"net/netip"

	"github.com/jincaiw/GoDDI/internal/dhcp/v6pool"
)

// maxBits is the width of an IPv6 address.
const maxBits = 128

// ErrExhausted means every candidate in the pool is already taken.
var ErrExhausted = errors.New("pool has no free candidate")

// ErrNotIPv6 means a v4 address reached a v6 allocator.
var ErrNotIPv6 = errors.New("candidate is not IPv6")

// Range is an inclusive interval of addresses already claimed. For a delegated
// prefix the caller passes the whole prefix, not just its base, so a later
// candidate inside it is refused.
type Range struct {
	Lo netip.Addr
	Hi netip.Addr
}

// NextAddress returns the lowest address in pool that no taken range covers.
//
// The answer starts at the pool's start and skips forward past each taken
// range, so the cost is proportional to the number of taken ranges rather than
// to the size of the pool.
func NextAddress(pool v6pool.Pool, taken []Range) (netip.Addr, error) {
	// Exclusions are part of the pool contract, not an optional argument the
	// caller may forget. Treat them exactly like already-taken ranges.
	taken = withExclusions(pool, taken)
	if pool.Kind != v6pool.KindAddress {
		return netip.Addr{}, fmt.Errorf("%w: pool %s is %s, not an address pool",
			ErrNotIPv6, pool.ID, pool.Kind)
	}
	if !pool.Start.Is6() || !pool.End.Is6() {
		return netip.Addr{}, ErrNotIPv6
	}
	if compare(pool.Start, pool.End) > 0 {
		return netip.Addr{}, fmt.Errorf("pool %s start %s is after end %s", pool.ID, pool.Start, pool.End)
	}

	candidate := pool.Start
	// Ranges arrive in arbitrary order; sorting by low bound lets one pass skip
	// forward without revisiting anything.
	for _, r := range sorted(taken) {
		if compare(candidate, r.Lo) < 0 {
			// The candidate is below this range and every later range, so it
			// is free.
			break
		}
		if compare(candidate, r.Hi) <= 0 {
			// The candidate is inside a taken range: jump past its end.
			next, ok := increment(r.Hi)
			if !ok || compare(next, pool.End) > 0 {
				return netip.Addr{}, fmt.Errorf("%w: pool %s", ErrExhausted, pool.ID)
			}
			candidate = next
		}
	}
	if compare(candidate, pool.End) > 0 {
		return netip.Addr{}, fmt.Errorf("%w: pool %s", ErrExhausted, pool.ID)
	}
	return candidate, nil
}

// NextPrefix returns the lowest delegatable prefix base in pool that no taken
// range covers.
//
// Candidates are whole prefixes of the pool's delegated length, so the search
// steps by that size. A taken range that starts inside a candidate prefix makes
// that whole prefix unavailable, because handing out a prefix that overlaps an
// existing claim would tell two clients they own the same address.
func NextPrefix(pool v6pool.Pool, taken []Range) (netip.Prefix, error) {
	taken = withExclusions(pool, taken)
	if pool.Kind != v6pool.KindPrefixDelegation {
		return netip.Prefix{}, fmt.Errorf("pool %s is %s, not a prefix_delegation pool",
			pool.ID, pool.Kind)
	}
	if !pool.Start.Is6() || !pool.End.Is6() {
		return netip.Prefix{}, ErrNotIPv6
	}
	if pool.Delegated <= 0 || pool.Delegated > maxBits {
		return netip.Prefix{}, fmt.Errorf("pool %s has an unusable delegated length %d",
			pool.ID, pool.Delegated)
	}
	if compare(pool.Start, pool.End) > 0 {
		return netip.Prefix{}, fmt.Errorf("pool %s start %s is after end %s", pool.ID, pool.Start, pool.End)
	}

	candidate := pool.Start
	for {
		if compare(candidate, pool.End) > 0 {
			return netip.Prefix{}, fmt.Errorf("%w: pool %s", ErrExhausted, pool.ID)
		}
		tail := prefixTail(candidate, pool.Delegated)
		if !overlapsAny(candidate, tail, taken) {
			return netip.PrefixFrom(candidate, pool.Delegated), nil
		}
		// Skip this candidate and everything up to the end of the range that
		// blocked it, so a large taken range costs one step, not many.
		next := nextBaseAfter(candidate, pool.Delegated, taken, tail)
		if !next.IsValid() {
			return netip.Prefix{}, fmt.Errorf("%w: pool %s", ErrExhausted, pool.ID)
		}
		candidate = next
	}
}

// overlapsAny reports whether the inclusive interval [lo, hi] touches any taken
// range.
func overlapsAny(lo, hi netip.Addr, taken []Range) bool {
	for _, r := range taken {
		if compare(lo, r.Hi) <= 0 && compare(r.Lo, hi) <= 0 {
			return true
		}
	}
	return false
}

// nextBaseAfter returns the next candidate base strictly above base, skipping
// every taken range that touches the candidate prefix.
//
// The candidate is `base` with tail `tail`. If a taken range reaches into it,
// the whole prefix is unavailable, so the next candidate is the first aligned
// base above that range's end. If nothing touches it, the next candidate is one
// step further.
func nextBaseAfter(base netip.Addr, bits int, taken []Range, tail netip.Addr) netip.Addr {
	step := new(big.Int).Lsh(big.NewInt(1), uint(maxBits-bits))
	cur := addrInt(base)
	end := addrInt(tail)
	for _, r := range sorted(taken) {
		lo, hi := addrInt(r.Lo), addrInt(r.Hi)
		if end.Cmp(lo) < 0 {
			// The range starts above this candidate, and ranges are ordered, so
			// no later range can touch it either.
			break
		}
		if cur.Cmp(hi) > 0 {
			// The range is entirely below this candidate.
			continue
		}
		// The range touches the candidate: move to the first aligned base
		// above the range's end.
		aligned := alignUp(new(big.Int).Add(hi, big.NewInt(1)), step)
		if aligned.Cmp(cur) > 0 {
			cur = aligned
		}
	}
	if cur.Cmp(addrInt(base)) == 0 {
		// Nothing blocked this candidate, so step forward by one prefix.
		cur.Add(cur, step)
	}
	if cur.BitLen() > maxBits {
		return netip.Addr{}
	}
	return intAddr(cur)
}

// prefixTail returns the highest address inside the prefix of length bits whose
// base is addr.
func prefixTail(addr netip.Addr, bits int) netip.Addr {
	full := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), uint(maxBits)), big.NewInt(1))
	host := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), uint(maxBits-bits)), big.NewInt(1))
	return intAddr(new(big.Int).Or(addrInt(addr), host).And(new(big.Int).Or(addrInt(addr), host), full))
}

// alignUp rounds v up to the next multiple of step.
func alignUp(v, step *big.Int) *big.Int {
	rem := new(big.Int).Mod(v, step)
	if rem.Sign() == 0 {
		return v
	}
	return new(big.Int).Add(v, new(big.Int).Sub(step, rem))
}

// sorted returns the ranges ordered by low bound. The caller's slice is not
// modified.
func sorted(taken []Range) []Range {
	out := make([]Range, len(taken))
	copy(out, taken)
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && compare(out[j].Lo, out[j-1].Lo) < 0; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

// increment returns addr+1, and false when the address space is exhausted.
func increment(addr netip.Addr) (netip.Addr, bool) {
	v := addrInt(addr)
	v.Add(v, big.NewInt(1))
	if v.BitLen() > maxBits {
		return netip.Addr{}, false
	}
	return intAddr(v), true
}

func addrInt(addr netip.Addr) *big.Int {
	b := addr.As16()
	return new(big.Int).SetBytes(b[:])
}

func intAddr(v *big.Int) netip.Addr {
	var b [16]byte
	v.FillBytes(b[:])
	return netip.AddrFrom16(b)
}

func compare(a, b netip.Addr) int {
	return addrInt(a).Cmp(addrInt(b))
}

// withExclusions appends the pool's declared exclusions to the taken ranges.
// The caller's slice is not modified.
func withExclusions(pool v6pool.Pool, taken []Range) []Range {
	if len(pool.Exclusions) == 0 {
		return taken
	}
	out := make([]Range, 0, len(taken)+len(pool.Exclusions))
	out = append(out, taken...)
	for _, ex := range pool.Exclusions {
		if pool.Kind == v6pool.KindPrefixDelegation && pool.Delegated > 0 {
			out = append(out, Range{Lo: ex.Lo, Hi: lastAddr(ex.Hi, pool.Delegated)})
			continue
		}
		out = append(out, Range{Lo: ex.Lo, Hi: ex.Hi})
	}
	return out
}

// lastAddr returns the tail of the prefix whose base is addr.
func lastAddr(addr netip.Addr, bits int) netip.Addr {
	if bits <= 0 || bits > maxBits {
		return addr
	}
	return prefixTail(addr, bits)
}
