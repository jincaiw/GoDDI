package v6alloc

import (
	"errors"
	"net/netip"
	"testing"

	"github.com/jincaiw/GoDDI/internal/dhcp/v6pool"
)

func addr(t *testing.T, s string) netip.Addr {
	t.Helper()
	a, err := netip.ParseAddr(s)
	if err != nil {
		t.Fatalf("parse %q: %v", s, err)
	}
	return a
}

func addressPool(t *testing.T, start, end string) v6pool.Pool {
	t.Helper()
	return v6pool.Pool{
		ID: "na", Kind: v6pool.KindAddress,
		Parent: netip.MustParsePrefix("2001:db8:1::/48"),
		Start:  addr(t, start), End: addr(t, end),
		ValidSecs: 3600,
	}
}

func pdPool(t *testing.T, start, end string, bits int) v6pool.Pool {
	t.Helper()
	return v6pool.Pool{
		ID: "pd", Kind: v6pool.KindPrefixDelegation,
		Parent: netip.MustParsePrefix("2001:db8:1::/48"),
		Start:  addr(t, start), End: addr(t, end),
		Delegated: bits, ValidSecs: 3600,
	}
}

// An empty pool hands out its first address.
func TestTheFirstAddressIsTheStartOfAnEmptyPool(t *testing.T) {
	got, err := NextAddress(addressPool(t, "2001:db8:1::10", "2001:db8:1::20"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got != addr(t, "2001:db8:1::10") {
		t.Fatalf("first address = %s, want 2001:db8:1::10", got)
	}
}

// A taken range is skipped entirely, and the answer is the first free address
// after it -- not the address after the range's first element.
func TestATakenRangeIsSkippedWhole(t *testing.T) {
	pool := addressPool(t, "2001:db8:1::10", "2001:db8:1::20")
	taken := []Range{{Lo: addr(t, "2001:db8:1::10"), Hi: addr(t, "2001:db8:1::14")}}

	got, err := NextAddress(pool, taken)
	if err != nil {
		t.Fatal(err)
	}
	if got != addr(t, "2001:db8:1::15") {
		t.Fatalf("address = %s, want 2001:db8:1::15", got)
	}
}

// Ranges arrive in any order; a later range must not hide an earlier gap.
func TestUnsortedTakenRangesStillFindTheLowestGap(t *testing.T) {
	pool := addressPool(t, "2001:db8:1::10", "2001:db8:1::20")
	taken := []Range{
		{Lo: addr(t, "2001:db8:1::15"), Hi: addr(t, "2001:db8:1::17")},
		{Lo: addr(t, "2001:db8:1::10"), Hi: addr(t, "2001:db8:1::11")},
	}

	got, err := NextAddress(pool, taken)
	if err != nil {
		t.Fatal(err)
	}
	if got != addr(t, "2001:db8:1::12") {
		t.Fatalf("address = %s, want 2001:db8:1::12", got)
	}
}

// A /64 pool must cost the same as a /120: nothing may enumerate its members.
func TestAHugePoolIsNotEnumerated(t *testing.T) {
	pool := v6pool.Pool{
		ID: "big", Kind: v6pool.KindAddress,
		Parent: netip.MustParsePrefix("2001:db8::/64"),
		Start:  addr(t, "2001:db8::"), End: addr(t, "2001:db8::ffff:ffff:ffff:ffff"),
		ValidSecs: 3600,
	}
	// One taken range far into the pool; the allocator must still answer
	// immediately from the start rather than walking the space.
	taken := []Range{{Lo: addr(t, "2001:db8::5"), Hi: addr(t, "2001:db8::9")}}

	got, err := NextAddress(pool, taken)
	if err != nil {
		t.Fatal(err)
	}
	if got != addr(t, "2001:db8::") {
		t.Fatalf("address = %s, want 2001:db8::", got)
	}

	// With the whole start blocked, the answer jumps past the range.
	taken = append(taken, Range{Lo: addr(t, "2001:db8::"), Hi: addr(t, "2001:db8::4")})
	got, err = NextAddress(pool, taken)
	if err != nil {
		t.Fatal(err)
	}
	if got != addr(t, "2001:db8::a") {
		t.Fatalf("address = %s, want 2001:db8::a", got)
	}
}

// A fully taken pool is exhausted rather than returning an address outside it.
func TestAFullyTakenPoolIsExhausted(t *testing.T) {
	pool := addressPool(t, "2001:db8:1::10", "2001:db8:1::12")
	taken := []Range{{Lo: addr(t, "2001:db8:1::10"), Hi: addr(t, "2001:db8:1::12")}}

	if _, err := NextAddress(pool, taken); !errors.Is(err, ErrExhausted) {
		t.Fatalf("err = %v, want ErrExhausted", err)
	}
}

// A prefix pool hands out whole prefixes of the delegated length.
func TestTheFirstPrefixIsTheStartOfAnEmptyPool(t *testing.T) {
	got, err := NextPrefix(pdPool(t, "2001:db8:1:100::", "2001:db8:1:300::", 56), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got.Addr() != addr(t, "2001:db8:1:100::") || got.Bits() != 56 {
		t.Fatalf("prefix = %s, want 2001:db8:1:100::/56", got)
	}
}

// A candidate prefix that overlaps an existing claim must not be handed out:
// two clients would then believe they own the same address.
func TestAPrefixOverlappingATakenRangeIsSkipped(t *testing.T) {
	pool := pdPool(t, "2001:db8:1:100::", "2001:db8:1:300::", 56)
	// A single address taken inside the first /56 makes that whole /56
	// unavailable.
	taken := []Range{{Lo: addr(t, "2001:db8:1:100::5"), Hi: addr(t, "2001:db8:1:100::5")}}

	got, err := NextPrefix(pool, taken)
	if err != nil {
		t.Fatal(err)
	}
	if got.Addr() != addr(t, "2001:db8:1:200::") {
		t.Fatalf("prefix = %s, want 2001:db8:1:200::/56", got)
	}
}

// The answer must always be an aligned base of the delegated length.
func TestEveryHandedOutPrefixIsAligned(t *testing.T) {
	pool := pdPool(t, "2001:db8:1:100::", "2001:db8:1:400::", 56)
	taken := []Range{
		{Lo: addr(t, "2001:db8:1:100::"), Hi: addr(t, "2001:db8:1:1ff:ffff:ffff:ffff:ffff")},
		{Lo: addr(t, "2001:db8:1:200::"), Hi: addr(t, "2001:db8:1:2ff:ffff:ffff:ffff:ffff")},
	}
	got, err := NextPrefix(pool, taken)
	if err != nil {
		t.Fatal(err)
	}
	if got.Bits() != 56 {
		t.Fatalf("prefix length = %d, want 56", got.Bits())
	}
	// An aligned /56 base has a zero byte at index 7.
	b := got.Addr().As16()
	if b[7] != 0 {
		t.Fatalf("prefix base %s is not aligned to /56", got.Addr())
	}
	if got.Addr() != addr(t, "2001:db8:1:300::") {
		t.Fatalf("prefix = %s, want 2001:db8:1:300::/56", got)
	}
}

// A prefix pool with no free candidate is exhausted.
func TestAFullyTakenPrefixPoolIsExhausted(t *testing.T) {
	pool := pdPool(t, "2001:db8:1:100::", "2001:db8:1:100::", 56)
	taken := []Range{{
		Lo: addr(t, "2001:db8:1:100::"),
		Hi: addr(t, "2001:db8:1:1ff:ffff:ffff:ffff:ffff"),
	}}
	if _, err := NextPrefix(pool, taken); !errors.Is(err, ErrExhausted) {
		t.Fatalf("err = %v, want ErrExhausted", err)
	}
}

// The two allocators must not be used interchangeably: an address pool has no
// delegated length, and a prefix pool hands out prefixes, not addresses.
func TestTheWrongKindIsRefused(t *testing.T) {
	if _, err := NextAddress(pdPool(t, "2001:db8:1:100::", "2001:db8:1:200::", 56), nil); err == nil {
		t.Fatal("NextAddress accepted a prefix_delegation pool")
	}
	if _, err := NextPrefix(addressPool(t, "2001:db8:1::10", "2001:db8:1::20"), nil); err == nil {
		t.Fatal("NextPrefix accepted an address pool")
	}
}

// An IPv4 address must never reach the v6 allocator.
func TestAnIPv4PoolIsRefused(t *testing.T) {
	pool := v6pool.Pool{
		ID: "v4", Kind: v6pool.KindAddress,
		Parent: netip.MustParsePrefix("192.0.2.0/24"),
		Start:  addr(t, "192.0.2.10"), End: addr(t, "192.0.2.20"),
		ValidSecs: 3600,
	}
	if _, err := NextAddress(pool, nil); !errors.Is(err, ErrNotIPv6) {
		t.Fatalf("err = %v, want ErrNotIPv6", err)
	}
}

// An excluded address is never a candidate. The exclusion is part of the pool,
// so a caller that forgets to pass it still cannot be handed one.
func TestAnExcludedAddressIsNeverHandedOut(t *testing.T) {
	pool := addressPool(t, "2001:db8:1::10", "2001:db8:1::20")
	pool.Exclusions = []v6pool.Range{{
		Lo: addr(t, "2001:db8:1::10"), Hi: addr(t, "2001:db8:1::14"),
	}}

	got, err := NextAddress(pool, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got != addr(t, "2001:db8:1::15") {
		t.Fatalf("address = %s, want the first address after the exclusion", got)
	}

	// Excluding the whole pool exhausts it rather than escaping the range.
	pool.Exclusions = []v6pool.Range{{
		Lo: addr(t, "2001:db8:1::10"), Hi: addr(t, "2001:db8:1::20"),
	}}
	if _, err := NextAddress(pool, nil); !errors.Is(err, ErrExhausted) {
		t.Fatalf("err = %v, want ErrExhausted", err)
	}
}

// An excluded delegated prefix is skipped as a whole.
func TestAnExcludedPrefixIsNeverHandedOut(t *testing.T) {
	pool := pdPool(t, "2001:db8:1:100::", "2001:db8:1:300::", 56)
	pool.Exclusions = []v6pool.Range{{
		Lo: addr(t, "2001:db8:1:100::"), Hi: addr(t, "2001:db8:1:100::"),
	}}
	got, err := NextPrefix(pool, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got.Addr() != addr(t, "2001:db8:1:200::") {
		t.Fatalf("prefix = %s, want 2001:db8:1:200::/56", got)
	}
}
