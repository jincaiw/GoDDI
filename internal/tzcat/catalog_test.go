package tzcat_test

import (
	"sort"
	"testing"
	"time"
	_ "time/tzdata" // the same embedded data the product binary will carry

	"github.com/jincaiw/GoDDI/internal/tzcat"
)

func TestCatalogueIsCompleteUniqueSortedAndLoadable(t *testing.T) {
	zones := tzcat.Zones()
	if len(zones) < 400 {
		t.Fatalf("catalogue has only %d zones", len(zones))
	}
	seen := map[string]bool{}
	for _, z := range zones {
		if seen[z] {
			t.Fatalf("duplicate zone %q", z)
		}
		seen[z] = true
		if _, err := time.LoadLocation(z); err != nil {
			t.Fatalf("zone %q is not loadable from the embedded tzdata: %v", z, err)
		}
	}
	if !seen["UTC"] || !seen["Asia/Shanghai"] {
		t.Fatalf("the catalogue is missing UTC or the contract default: %v", seen)
	}
	sorted := append([]string(nil), zones...)
	sort.Strings(sorted)
	for i := range zones {
		if zones[i] != sorted[i] {
			t.Fatalf("the catalogue is not sorted at %d: %q vs %q", i, zones[i], sorted[i])
		}
	}
	// The mutation endpoint must refuse these even though time.LoadLocation
	// accepts Local and POSIX strings; membership is by identity only.
	for _, bad := range []string{"Local", "CST", "+08:00", "../../etc/passwd", "UTC+8"} {
		if tzcat.Contains(bad) {
			t.Fatalf("%q must not be a canonical identifier", bad)
		}
	}
}

func TestVersionIsTheDeclaredIANARelease(t *testing.T) {
	// The version is a fixed asset. Guard its shape so a typo cannot publish a
	// catalogue that looks authoritative but names no real release.
	v := tzcat.Version()
	if len(v) != 5 || v[:4] < "2000" || v[:4] > "2100" || v[4] < 'a' || v[4] > 'z' {
		t.Fatalf("tzdbVersion = %q, want IANA release form YYYYa", v)
	}
}
