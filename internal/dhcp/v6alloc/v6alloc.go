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
	"slices"

	"github.com/jincaiw/GoDDI/internal/dhcp/v6pool"
)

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

// NextAddress returns the first address outside the pool exclusions and
// occupied ranges. Both address and prefix allocation use the same sweep.
func NextAddress(pool v6pool.Pool, taken []Range) (netip.Addr, error) {
	if pool.Kind != v6pool.KindAddress {
		return netip.Addr{}, fmt.Errorf("pool %s is not an address pool", pool.ID)
	}
	return first(pool, taken, 128)
}

func NextPrefix(pool v6pool.Pool, taken []Range) (netip.Prefix, error) {
	if pool.Kind != v6pool.KindPrefixDelegation {
		return netip.Prefix{}, fmt.Errorf("pool %s is not a prefix pool", pool.ID)
	}
	a, err := first(pool, taken, pool.Delegated)
	if err != nil {
		return netip.Prefix{}, err
	}
	return netip.PrefixFrom(a, pool.Delegated), nil
}

// Last returns the inclusive upper bound without iterating over host addresses.
func Last(p netip.Prefix) netip.Addr {
	if !p.IsValid() || !p.Addr().Is6() || p.Addr().Is4In6() {
		return netip.Addr{}
	}
	raw := p.Addr().As16()
	for i := p.Bits() / 8; i < 16; i++ {
		raw[i] |= byte(0xff >> max(p.Bits()-8*i, 0))
	}
	return netip.AddrFrom16(raw)
}

func valid(a netip.Addr) bool { return a.Is6() && !a.Is4In6() && a.Zone() == "" }

// visitGaps visits free spans of complete child prefixes. A single occupied
// address blocks its whole child. Sorting once also handles overlapping
// holds, reservations and assignments without counting any of them twice.
func visitGaps(start, end netip.Addr, bits int, taken []Range, visit func(netip.Addr, netip.Addr) bool) error {
	if !valid(start) || !valid(end) {
		return ErrNotIPv6
	}
	if bits < 1 || bits > 128 || end.Less(start) || netip.PrefixFrom(start, bits).Masked().Addr() != start || Last(netip.PrefixFrom(end, bits)) != end {
		return v6pool.ErrUnalignedPrefix
	}
	ordered := slices.Clone(taken)
	for _, r := range ordered {
		if !valid(r.Lo) || !valid(r.Hi) || r.Hi.Less(r.Lo) {
			return fmt.Errorf("invalid occupied IPv6 interval")
		}
	}
	slices.SortFunc(ordered, func(a, b Range) int { return a.Lo.Compare(b.Lo) })
	next := start
	for _, r := range ordered {
		if r.Hi.Less(next) {
			continue
		}
		if r.Lo.Compare(end) > 0 {
			break
		}
		lo := netip.PrefixFrom(r.Lo, bits).Masked().Addr()
		if next.Less(lo) && !visit(next, lo.Prev()) {
			return nil
		}
		hi := Last(netip.PrefixFrom(r.Hi, bits))
		if !hi.Less(end) {
			return nil
		}
		next = hi.Next()
	}
	visit(next, end)
	return nil
}

func first(pool v6pool.Pool, taken []Range, bits int) (netip.Addr, error) {
	if !valid(pool.Start) || !valid(pool.End) {
		return netip.Addr{}, ErrNotIPv6
	}
	if bits < 1 || bits > 128 || netip.PrefixFrom(pool.End, bits).Masked().Addr() != pool.End {
		return netip.Addr{}, v6pool.ErrUnalignedPrefix
	}
	var result netip.Addr
	err := visitGaps(pool.Start, Last(netip.PrefixFrom(pool.End, bits)), bits, withExclusions(pool, taken), func(lo, _ netip.Addr) bool {
		result = lo
		return false
	})
	if err != nil {
		return netip.Addr{}, err
	}
	if !result.IsValid() {
		return netip.Addr{}, fmt.Errorf("%w: pool %s", ErrExhausted, pool.ID)
	}
	return result, nil
}

// Available returns an exact count and a bounded sample. The count can
// exceed uint64. The sample is independent of the size of the address space.
func Available(parent netip.Prefix, bits int, taken []Range, limit int) (*big.Int, []netip.Prefix, error) {
	if !parent.IsValid() || bits <= parent.Bits() || bits > 128 || limit < 0 || limit > 100 {
		return nil, nil, fmt.Errorf("invalid child length or sample limit")
	}
	count := new(big.Int)
	sample := make([]netip.Prefix, 0, limit)
	err := visitGaps(parent.Masked().Addr(), Last(parent), bits, taken, func(lo, hi netip.Addr) bool {
		a, b := lo.As16(), hi.As16()
		span := new(big.Int).Sub(new(big.Int).SetBytes(b[:]), new(big.Int).SetBytes(a[:]))
		span.Add(span, big.NewInt(1))
		count.Add(count, span.Rsh(span, uint(128-bits)))
		for len(sample) < limit && lo.IsValid() && !hi.Less(lo) {
			p := netip.PrefixFrom(lo, bits)
			sample = append(sample, p)
			lo = Last(p).Next()
		}
		return true
	})
	if err != nil {
		return nil, nil, err
	}
	return count, sample, nil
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
			out = append(out, Range{Lo: ex.Lo, Hi: Last(netip.PrefixFrom(ex.Hi, pool.Delegated))})
			continue
		}
		out = append(out, Range{Lo: ex.Lo, Hi: ex.Hi})
	}
	return out
}
