package v6ingress

import (
	"errors"
	"net/netip"
	"testing"
)

func prefix(t *testing.T, s string) netip.Prefix {
	t.Helper()
	p, err := netip.ParsePrefix(s)
	if err != nil {
		t.Fatalf("parse %q: %v", s, err)
	}
	return p
}

func ip(t *testing.T, s string) netip.Addr {
	t.Helper()
	a, err := netip.ParseAddr(s)
	if err != nil {
		t.Fatalf("parse %q: %v", s, err)
	}
	return a
}

// One exact rule must match a direct client on its configured interface.
func TestADirectClientMatchesOneRule(t *testing.T) {
	table, err := Compile([]Rule{{
		Interface: "eth0", LinkAddress: prefix(t, "::/128"),
		SourceCIDR: prefix(t, "::/128"), PoolID: "pool-na",
	}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := table.Match(Packet{
		Interface: "eth0", LinkAddress: ip(t, "::"), Source: ip(t, "::"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if got != "pool-na" {
		t.Fatalf("pool = %s, want pool-na", got)
	}
}

// Two rules that could both match one packet make the table invalid, not
// "first wins". Order-dependent scope selection is exactly what R11-017 bans.
func TestAmbiguousRulesAreRefusedAtCompile(t *testing.T) {
	_, err := Compile([]Rule{
		{Interface: "eth0", LinkAddress: prefix(t, "2001:db8:1::/64"),
			SourceCIDR: prefix(t, "fd00::/64"), PoolID: "pool-a"},
		{Interface: "eth0", LinkAddress: prefix(t, "2001:db8:1::/64"),
			SourceCIDR: prefix(t, "fd00::/32"), PoolID: "pool-b"},
	})
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("err = %v, want ErrInvalid", err)
	}
}

// A direct packet must not be able to select a relay rule by putting a relay
// address in a client-supplied option: the link-address here comes from the
// verified Relay-Forward header, not from the client.
func TestADirectPacketCannotSelectARelayRule(t *testing.T) {
	table, err := Compile([]Rule{
		{Interface: "eth0", LinkAddress: prefix(t, "2001:db8:1::/64"),
			SourceCIDR: prefix(t, "fd00::/64"), PoolID: "relay-pool"},
		{Interface: "eth0", LinkAddress: prefix(t, "::/128"),
			SourceCIDR: prefix(t, "::/128"), PoolID: "direct-pool"},
	})
	if err != nil {
		t.Fatal(err)
	}
	// The socket sees a direct packet: no link-address and a wildcard source.
	got, err := table.Match(Packet{
		Interface: "eth0", LinkAddress: ip(t, "::"), Source: ip(t, "::"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if got != "direct-pool" {
		t.Fatalf("pool = %s, want direct-pool", got)
	}
}

// A relay on a different interface must not match a rule for this interface,
// even when its link-address and source fall inside the configured prefixes.
// That is the cross-VRF boundary.
func TestACrossVRFPacketIsSilent(t *testing.T) {
	table, err := Compile([]Rule{{
		Interface: "eth0", LinkAddress: prefix(t, "2001:db8:1::/64"),
		SourceCIDR: prefix(t, "fd00::/64"), PoolID: "pool-a",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := table.Match(Packet{
		Interface: "eth9", LinkAddress: ip(t, "2001:db8:1::1"),
		Source: ip(t, "fd00::1"),
	}); !errors.Is(err, ErrSilent) {
		t.Fatalf("err = %v, want ErrSilent", err)
	}
}

// A packet from an untrusted source is silent even if its link-address would
// otherwise select a pool.
func TestAnUntrustedRelaySourceIsSilent(t *testing.T) {
	table, err := Compile([]Rule{{
		Interface: "eth0", LinkAddress: prefix(t, "2001:db8:1::/64"),
		SourceCIDR: prefix(t, "fd00::/64"), PoolID: "pool-a",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := table.Match(Packet{
		Interface: "eth0", LinkAddress: ip(t, "2001:db8:1::1"),
		Source: ip(t, "2001:db8:99::1"),
	}); !errors.Is(err, ErrSilent) {
		t.Fatalf("err = %v, want ErrSilent", err)
	}
}

// No matching rule is silence, never a default pool.
func TestNoMatchIsSilent(t *testing.T) {
	table, err := Compile([]Rule{{
		Interface: "eth0", LinkAddress: prefix(t, "2001:db8:1::/64"),
		SourceCIDR: prefix(t, "fd00::/64"), PoolID: "pool-a",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := table.Match(Packet{
		Interface: "eth0", LinkAddress: ip(t, "2001:db8:2::1"),
		Source: ip(t, "fd00::1"),
	}); !errors.Is(err, ErrSilent) {
		t.Fatalf("err = %v, want ErrSilent", err)
	}
}

// A direct rule and a relay rule for the same interface are allowed when their
// link-addresses are disjoint: that is the normal dual-mode deployment.
func TestDirectAndRelayRulesCanCoexistWhenDisjoint(t *testing.T) {
	table, err := Compile([]Rule{
		{Interface: "eth0", LinkAddress: prefix(t, "::/128"),
			SourceCIDR: prefix(t, "::/128"), PoolID: "direct"},
		{Interface: "eth0", LinkAddress: prefix(t, "2001:db8:1::/64"),
			SourceCIDR: prefix(t, "fd00::/64"), PoolID: "relay"},
	})
	if err != nil {
		t.Fatalf("disjoint rules must compile: %v", err)
	}
	if got, err := table.Match(Packet{
		Interface: "eth0", LinkAddress: ip(t, "2001:db8:1::1"),
		Source: ip(t, "fd00::1"),
	}); err != nil || got != "relay" {
		t.Fatalf("relay match = %s, %v", got, err)
	}
}
