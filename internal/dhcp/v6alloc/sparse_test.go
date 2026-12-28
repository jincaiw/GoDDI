package v6alloc

import (
	"net/netip"
	"testing"

	"github.com/jincaiw/GoDDI/internal/dhcp/v6pool"
)

func BenchmarkDelegationAfterOccupiedPrefixes(b *testing.B) {
	p := v6pool.Pool{ID: "east", Kind: v6pool.KindPrefixDelegation, Parent: netip.MustParsePrefix("2001:db8::/32"), Start: netip.MustParseAddr("2001:db8::"), End: netip.MustParseAddr("2001:db8:ffff:ffff::"), Delegated: 64, ValidSecs: 3600}
	var occupied []Range
	for i := 127; i >= 0; i-- {
		raw := p.Start.As16()
		raw[7] = byte(i)
		a := netip.AddrFrom16(raw)
		occupied = append(occupied, Range{Lo: a, Hi: a})
	}
	want := netip.MustParsePrefix("2001:db8:0:80::/64")
	b.ReportAllocs()
	for b.Loop() {
		got, err := NextPrefix(p, occupied)
		if err != nil || got != want {
			b.Fatal(got, err)
		}
	}
}

func TestAvailableSparsePrefixes(t *testing.T) {
	parent := netip.MustParsePrefix("2001:db8::/64")
	total, sample, err := Available(parent, 128, nil, 4)
	if err != nil || total.String() != "18446744073709551616" || len(sample) != 4 || sample[3].String() != "2001:db8::3/128" {
		t.Fatal(total, sample, err)
	}
	maxAddr := netip.MustParseAddr("ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff")
	last := netip.MustParsePrefix("ffff:ffff:ffff:ffff:ffff:ffff:ffff:fffe/127")
	total, sample, err = Available(last, 128, []Range{{Lo: maxAddr, Hi: maxAddr}}, 4)
	if err != nil || total.Int64() != 1 || len(sample) != 1 || sample[0].Addr() != last.Addr() {
		t.Fatal(total, sample, err)
	}
	for i := 0; i < 128; i++ {
		p := netip.PrefixFrom(parent.Addr(), i)
		tail := Last(p)
		if !p.Contains(tail) || p.Contains(tail.Next()) {
			t.Fatal(p, tail)
		}
	}
	for _, bits := range []int{0, 63, 64, 129} {
		if _, _, err = Available(parent, bits, nil, 1); err == nil {
			t.Fatal(bits)
		}
	}
}

// A small exhaustive reference checks sorting, overlapping intervals, tails
// and exact boundaries. The production algorithm never walks host addresses.
func TestSparseCountMatchesTinyReference(t *testing.T) {
	parent := netip.MustParsePrefix("2001:db8::/120")
	addr := func(i int) netip.Addr { b := parent.Addr().As16(); b[15] = byte(i); return netip.AddrFrom16(b) }
	for j := 0; j < 200; j++ {
		var taken []Range
		occupied := [256]bool{}
		for i := 0; i < j%14; i++ {
			x := (j*17 + 151*i) % 256
			y := min(255, x+(i*i+j*3)%51)
			taken = append(taken, Range{Lo: addr(x), Hi: addr(y)})
			for n := x; n <= y; n++ {
				occupied[n] = true
			}
		}
		for bits := 121; bits <= 128; bits++ {
			step := 1 << (128 - bits)
			want := 0
			var first netip.Addr
			for i := 0; i < 256; i += step {
				blocked := false
				for n := i; n < i+step; n++ {
					if occupied[n] {
						blocked = true
						break
					}
				}
				if !blocked {
					if want == 0 {
						first = addr(i)
					}
					want++
				}
			}
			total, sample, err := Available(parent, bits, taken, 3)
			if err != nil || int(total.Int64()) != want || len(sample) != min(3, want) || (want > 0 && sample[0].Addr() != first) {
				t.Fatalf("case=%d bits=%d want=%d got=%v %v err=%v", j, bits, want, total, sample, err)
			}
		}
	}
}
