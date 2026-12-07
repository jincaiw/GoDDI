package queryprivacy

import "testing"

func TestTheDefaultPolicyKeepsEnoughToDiagnoseAndNoMore(t *testing.T) {
	p := Default()
	gotIP, gotPort, gotName := p.Redact("192.0.2.137", 53000, "www.example.test.")

	if gotIP != "192.0.2.0" {
		t.Fatalf("client ip = %q, want the /24 prefix", gotIP)
	}
	if gotPort != 0 {
		t.Fatalf("client port = %d, want it dropped", gotPort)
	}
	if gotName != "www.example.test." {
		t.Fatalf("query name = %q, want it preserved by default", gotName)
	}
}

// A v6 address is truncated further because a /64 is one host on most networks.
func TestAnIPv6ClientIsTruncatedToItsSitePrefix(t *testing.T) {
	p := Default()
	got, _, _ := p.Redact("2001:db8:abcd:1234:5678::1", 53000, "x.example.test.")
	if got != "2001:db8:abcd::" {
		t.Fatalf("client ip = %q, want the /48 prefix", got)
	}
}

// An unparsable address must not survive: a malformed value in a log is not a
// reason to keep an identifier.
func TestAnUnparsableAddressIsNotPassedThrough(t *testing.T) {
	p := Default()
	got, _, _ := p.Redact("not-an-ip", 1, "x.example.test.")
	if got != "invalid" {
		t.Fatalf("client ip = %q, want it replaced", got)
	}
}

// The name-hiding policy keeps the registrable shape, which is what tells an
// operator which zone is involved without saying which host asked.
func TestHideQueryNameKeepsTheRegistrableShape(t *testing.T) {
	p := Policy{MaskClientIP: true, DropClientPort: true, HideQueryName: true}
	for _, tc := range []struct{ in, want string }{
		{"www.example.test.", "*.example.test"},
		{"a.b.c.example.test.", "*.example.test"},
		{"example.test.", "example.test"},
		{"singlehost", "redacted"},
		{"", ""},
	} {
		_, _, got := p.Redact("192.0.2.1", 1, tc.in)
		if got != tc.want {
			t.Errorf("maskName(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// An operator who has decided the full log is acceptable gets everything back.
func TestTheNonePolicyChangesNothing(t *testing.T) {
	p := None()
	gotIP, gotPort, gotName := p.Redact("192.0.2.137", 53000, "www.example.test.")
	if gotIP != "192.0.2.137" || gotPort != 53000 || gotName != "www.example.test." {
		t.Fatalf("none policy changed the entry: %q %d %q", gotIP, gotPort, gotName)
	}
}
