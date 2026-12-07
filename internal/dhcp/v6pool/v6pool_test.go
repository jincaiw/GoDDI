package v6pool

import (
	"errors"
	"net/netip"
	"testing"
)

func mustAddr(t *testing.T, s string) netip.Addr {
	t.Helper()
	a, err := netip.ParseAddr(s)
	if err != nil {
		t.Fatalf("parse %q: %v", s, err)
	}
	return a
}

func mustPrefix(t *testing.T, s string) netip.Prefix {
	t.Helper()
	p, err := netip.ParsePrefix(s)
	if err != nil {
		t.Fatalf("parse prefix %q: %v", s, err)
	}
	return p
}

// An IA_PD pool names the bases of whole delegatable prefixes inside one parent,
// so an unaligned boundary is not "a slightly wrong pool" -- it is a pool that
// would hand out a prefix the parent does not cleanly contain.
func TestAnUnalignedDelegationBoundaryIsRefused(t *testing.T) {
	parent := mustPrefix(t, "2001:db8:1::/48")

	for _, tc := range []struct {
		name  string
		start string
		end   string
	}{
		{"unaligned start", "2001:db8:1:100::1", "2001:db8:1:200::"},
		{"unaligned end", "2001:db8:1:100::", "2001:db8:1:200::1"},
		{"both unaligned", "2001:db8:1:100::1", "2001:db8:1:200::3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := Validate(Pool{
				ID: "pd", Kind: KindPrefixDelegation, Parent: parent,
				Start: mustAddr(t, tc.start), End: mustAddr(t, tc.end),
				Delegated: 56, ValidSecs: 3600,
			})
			if !errors.Is(err, ErrUnalignedPrefix) {
				t.Fatalf("err = %v, want ErrUnalignedPrefix", err)
			}
		})
	}
}

// The delegated length has to be longer than the parent and at most 128. A
// length equal to or shorter than the parent would delegate the parent itself,
// which the operator already owns.
func TestADelegatedLengthOutsideItsBoundsIsRefused(t *testing.T) {
	parent := mustPrefix(t, "2001:db8:1::/48")

	for _, tc := range []struct {
		name      string
		delegated int
		want      error
	}{
		{"equal to parent", 48, ErrDelegatedLengthNotLonger},
		{"shorter than parent", 40, ErrDelegatedLengthNotLonger},
		{"longer than 128", 129, ErrDelegatedLengthTooLong},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := Validate(Pool{
				ID: "pd", Kind: KindPrefixDelegation, Parent: parent,
				Start: mustAddr(t, "2001:db8:1:100::"), End: mustAddr(t, "2001:db8:1:200::"),
				Delegated: tc.delegated, ValidSecs: 3600,
			})
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}

	if err := Validate(Pool{
		ID: "pd", Kind: KindPrefixDelegation, Parent: parent,
		Start: mustAddr(t, "2001:db8:1:100::"), End: mustAddr(t, "2001:db8:1:200::"),
		ValidSecs: 3600,
	}); !errors.Is(err, ErrDelegatedLengthRequired) {
		t.Fatalf("missing delegated length err = %v, want ErrDelegatedLengthRequired", err)
	}
}

// An address pool is IA_NA. Carrying a delegated length on one is a category
// error: the two kinds hand out different things.
func TestAnAddressPoolMustNotCarryADelegatedLength(t *testing.T) {
	err := Validate(Pool{
		ID: "na", Kind: KindAddress, Parent: mustPrefix(t, "2001:db8:1::/48"),
		Start: mustAddr(t, "2001:db8:1::10"), End: mustAddr(t, "2001:db8:1::20"),
		Delegated: 56, ValidSecs: 3600,
	})
	if !errors.Is(err, ErrDelegatedLengthOnAddress) {
		t.Fatalf("err = %v, want ErrDelegatedLengthOnAddress", err)
	}
}

// A pool has to stay inside its parent, and the last delegated prefix has to
// end inside the parent too -- the range covers through that tail.
func TestAPoolOutsideItsParentIsRefused(t *testing.T) {
	parent := mustPrefix(t, "2001:db8:1::/48")

	if err := Validate(Pool{
		ID: "na", Kind: KindAddress, Parent: parent,
		Start: mustAddr(t, "2001:db8:2::10"), End: mustAddr(t, "2001:db8:2::20"),
		ValidSecs: 3600,
	}); !errors.Is(err, ErrOutsideParent) {
		t.Fatalf("err = %v, want ErrOutsideParent", err)
	}

	// The parent is /48, the delegation is /56, and the last base sits in the
	// final /56 of the parent: that prefix still ends inside the parent.
	if err := Validate(Pool{
		ID: "pd-ok", Kind: KindPrefixDelegation, Parent: parent,
		Start: mustAddr(t, "2001:db8:1:100::"), End: mustAddr(t, "2001:db8:1:ff00::"),
		Delegated: 56, ValidSecs: 3600,
	}); err != nil {
		t.Fatalf("the last prefix of the parent must be legal: %v", err)
	}
}

// A v6 binding carries two lifetimes, and preferred must never exceed valid.
func TestLifetimesMustBeOrdered(t *testing.T) {
	parent := mustPrefix(t, "2001:db8:1::/48")
	base := Pool{
		ID: "na", Kind: KindAddress, Parent: parent,
		Start: mustAddr(t, "2001:db8:1::10"), End: mustAddr(t, "2001:db8:1::20"),
	}

	for _, tc := range []struct{ valid, preferred int }{
		{3600, 3601},
		{0, 1},
		{-1, 0},
	} {
		p := base
		p.ValidSecs, p.PreferredS = tc.valid, tc.preferred
		if err := Validate(p); !errors.Is(err, ErrLifetimeInvalid) {
			t.Errorf("valid=%d preferred=%d err = %v, want ErrLifetimeInvalid",
				tc.valid, tc.preferred, err)
		}
	}

	p := base
	p.ValidSecs, p.PreferredS = 3600, 2880
	if err := Validate(p); err != nil {
		t.Fatalf("valid=3600 preferred=2880 must be legal: %v", err)
	}
}

// The default preferred lifetime is floor(valid * 0.8) and must never exceed
// valid, so the default can never produce an invalid binding on its own.
func TestTheDefaultPreferredLifetimeNeverExceedsValid(t *testing.T) {
	for _, valid := range []int{1, 7, 100, 600, 3600, 86400} {
		got := PreferredFor(valid)
		if got > valid {
			t.Errorf("PreferredFor(%d) = %d, which exceeds valid", valid, got)
		}
		if got != valid*8/10 {
			t.Errorf("PreferredFor(%d) = %d, want floor(valid*0.8) = %d", valid, got, valid*8/10)
		}
	}
	if got := PreferredFor(0); got != 0 {
		t.Errorf("PreferredFor(0) = %d, want 0", got)
	}
}

// Two pools that claim the same address or prefix would let two clients be told
// they own the same thing. An IA_PD claim is widened to the tail of its last
// prefix, so an address inside a delegated prefix is an overlap.
func TestOverlappingClaimsAreRefused(t *testing.T) {
	parent := mustPrefix(t, "2001:db8:1::/48")

	na := Pool{
		ID: "na", Kind: KindAddress, Parent: parent,
		Start: mustAddr(t, "2001:db8:1::10"), End: mustAddr(t, "2001:db8:1::20"),
		ValidSecs: 3600,
	}
	naClash := Pool{
		ID: "na-clash", Kind: KindAddress, Parent: parent,
		Start: mustAddr(t, "2001:db8:1::20"), End: mustAddr(t, "2001:db8:1::30"),
		ValidSecs: 3600,
	}
	naApart := Pool{
		ID: "na-apart", Kind: KindAddress, Parent: parent,
		Start: mustAddr(t, "2001:db8:1::30"), End: mustAddr(t, "2001:db8:1::40"),
		ValidSecs: 3600,
	}
	pd := Pool{
		ID: "pd", Kind: KindPrefixDelegation, Parent: parent,
		Start: mustAddr(t, "2001:db8:1:100::"), End: mustAddr(t, "2001:db8:1:200::"),
		Delegated: 56, ValidSecs: 3600,
	}
	// An address that falls inside the delegated /56 the PD pool claims.
	naInsidePD := Pool{
		ID: "na-inside", Kind: KindAddress, Parent: parent,
		Start: mustAddr(t, "2001:db8:1:100::5"), End: mustAddr(t, "2001:db8:1:100::9"),
		ValidSecs: 3600,
	}

	if !Overlaps(na, naClash) {
		t.Error("ranges sharing one boundary address must overlap")
	}
	if Overlaps(na, naApart) {
		t.Error("disjoint ranges must not overlap")
	}
	if !Overlaps(pd, naInsidePD) {
		t.Error("an address inside a delegated prefix must count as overlapping the PD claim")
	}
	if err := ValidateAll([]Pool{na, naClash}); !errors.Is(err, ErrOverlap) {
		t.Errorf("ValidateAll err = %v, want ErrOverlap", err)
	}
	if err := ValidateAll([]Pool{na, naApart}); err != nil {
		t.Errorf("ValidateAll on disjoint pools = %v, want nil", err)
	}
	if err := ValidateAll([]Pool{pd, naInsidePD}); !errors.Is(err, ErrOverlap) {
		t.Errorf("ValidateAll with an address inside a delegated prefix = %v, want ErrOverlap", err)
	}
}

// A pool that is itself illegal must not be reported as an overlap: the two
// refusals mean different things to the operator.
func TestAnIllegalPoolIsReportedBeforeAnOverlap(t *testing.T) {
	parent := mustPrefix(t, "2001:db8:1::/48")
	bad := Pool{
		ID: "bad", Kind: KindPrefixDelegation, Parent: parent,
		Start: mustAddr(t, "2001:db8:1:100::1"), End: mustAddr(t, "2001:db8:1:200::"),
		Delegated: 56, ValidSecs: 3600,
	}
	good := Pool{
		ID: "good", Kind: KindAddress, Parent: parent,
		Start: mustAddr(t, "2001:db8:1::10"), End: mustAddr(t, "2001:db8:1::20"),
		ValidSecs: 3600,
	}
	if err := ValidateAll([]Pool{bad, good}); !errors.Is(err, ErrUnalignedPrefix) {
		t.Fatalf("err = %v, want ErrUnalignedPrefix", err)
	}
}

// An IPv4 address is not an IPv6 pool, and mixing the families must be refused
// rather than compared as if they were the same number.
func TestAnIPv4PoolIsRefused(t *testing.T) {
	err := Validate(Pool{
		ID: "v4", Kind: KindAddress, Parent: mustPrefix(t, "192.0.2.0/24"),
		Start: mustAddr(t, "192.0.2.10"), End: mustAddr(t, "192.0.2.20"),
		ValidSecs: 3600,
	})
	if !errors.Is(err, ErrNotIPv6) {
		t.Fatalf("err = %v, want ErrNotIPv6", err)
	}
}

// An exclusion is a hole in the pool. It must be inside the pool, ordered, and
// aligned to the delegation unit when the pool delegates prefixes: an
// exclusion expressed in the wrong unit would carve out one address of a /56
// while still handing out the rest of it.
func TestExclusionsMustBeInsideThePoolAndAligned(t *testing.T) {
	parent := mustPrefix(t, "2001:db8:1::/48")
	base := Pool{
		ID: "na", Kind: KindAddress, Parent: parent,
		Start: mustAddr(t, "2001:db8:1::10"), End: mustAddr(t, "2001:db8:1::20"),
		ValidSecs: 3600,
	}

	ok := base
	ok.Exclusions = []Range{{
		Lo: mustAddr(t, "2001:db8:1::15"), Hi: mustAddr(t, "2001:db8:1::17"),
	}}
	if err := Validate(ok); err != nil {
		t.Fatalf("an in-pool exclusion must be legal: %v", err)
	}

	outside := base
	outside.Exclusions = []Range{{
		Lo: mustAddr(t, "2001:db8:1::30"), Hi: mustAddr(t, "2001:db8:1::31"),
	}}
	if err := Validate(outside); !errors.Is(err, ErrOutsideParent) {
		t.Errorf("an out-of-pool exclusion err = %v, want ErrOutsideParent", err)
	}

	reversed := base
	reversed.Exclusions = []Range{{
		Lo: mustAddr(t, "2001:db8:1::18"), Hi: mustAddr(t, "2001:db8:1::16"),
	}}
	if err := Validate(reversed); !errors.Is(err, ErrStartAfterEnd) {
		t.Errorf("a reversed exclusion err = %v, want ErrStartAfterEnd", err)
	}

	overlapping := base
	overlapping.Exclusions = []Range{
		{Lo: mustAddr(t, "2001:db8:1::12"), Hi: mustAddr(t, "2001:db8:1::15")},
		{Lo: mustAddr(t, "2001:db8:1::14"), Hi: mustAddr(t, "2001:db8:1::16")},
	}
	if err := Validate(overlapping); !errors.Is(err, ErrOverlap) {
		t.Errorf("overlapping exclusions err = %v, want ErrOverlap", err)
	}

	// A PD exclusion must sit on the delegation boundary.
	pd := Pool{
		ID: "pd", Kind: KindPrefixDelegation, Parent: parent,
		Start: mustAddr(t, "2001:db8:1:100::"), End: mustAddr(t, "2001:db8:1:200::"),
		Delegated: 56, ValidSecs: 3600,
		Exclusions: []Range{{
			Lo: mustAddr(t, "2001:db8:1:100::1"), Hi: mustAddr(t, "2001:db8:1:100::2"),
		}},
	}
	if err := Validate(pd); !errors.Is(err, ErrUnalignedPrefix) {
		t.Errorf("an unaligned PD exclusion err = %v, want ErrUnalignedPrefix", err)
	}
}

// A pool that reaches outside its declared subnet is a wrong draft.
func TestAPoolOutsideItsSubnetIsRefused(t *testing.T) {
	p := Pool{
		ID: "na", Kind: KindAddress,
		Parent: mustPrefix(t, "2001:db8:1::/48"),
		Subnet: mustPrefix(t, "2001:db8:1:100::/64"),
		Start:  mustAddr(t, "2001:db8:1::10"), End: mustAddr(t, "2001:db8:1::20"),
		ValidSecs: 3600,
	}
	if err := Validate(p); !errors.Is(err, ErrOutsideParent) {
		t.Fatalf("err = %v, want ErrOutsideParent", err)
	}
}
