package zone

import (
	"testing"

	"github.com/miekg/dns"
)

func TestSnapshotNameIndex(t *testing.T) {
	const apex = "example."
	outer, inner := &dns.A{}, &dns.A{}
	z := &zoneData{records: map[string][]dns.RR{
		"*.example.": {outer}, "*.sub.example.": {inner},
		`a\.b.deep.sub.example.`: {inner},
		"x.other.":               {outer},
	}}
	z.indexNames(apex)
	if len(z.emptyNames) != 2 {
		t.Fatalf("unexpected ancestors: %v", z.emptyNames)
	}
	for _, parent := range []string{"deep.sub.example.", "sub.example."} {
		if _, ok := z.emptyNames[parent]; !ok {
			t.Errorf("missing ancestor %s", parent)
		}
	}
	for name, want := range map[string]dns.RR{
		"x.sub.example.": inner, "a.b.example.": outer, `x\.sub.example.`: outer,
		"example.": nil, "badexample.": nil, "x.other.": nil,
	} {
		got := z.wildcard(apex, name)
		if want == nil && got != nil || want != nil && (len(got) != 1 || got[0] != want) {
			t.Errorf("wrong wildcard for %q: %v", name, got)
		}
	}
}
