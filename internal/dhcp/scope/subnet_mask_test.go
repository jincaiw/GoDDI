package scope

import (
	"net"
	"testing"
)

// A scope is created from a CIDR. The mask the client is told has to come from
// that CIDR: a reply with no option 1 leaves the client to configure the
// address it was given with a /0 prefix, which makes every address look
// on-link and breaks routing for the whole segment.
func TestACreatedScopeCarriesTheMaskOfItsCIDR(t *testing.T) {
	m := NewManager(newScopeDB(t))

	for _, tc := range []struct{ cidr, wantMask string }{
		{"10.77.3.0/24", "255.255.255.0"},
		{"192.168.244.0/26", "255.255.255.192"},
		{"172.16.0.0/16", "255.255.0.0"},
	} {
		_, ipNet, err := net.ParseCIDR(tc.cidr)
		if err != nil {
			t.Fatal(err)
		}
		start := firstHost(ipNet).String()
		end := lastHost(ipNet).String()
		sc, err := m.CreateScope(ScopeOptions{
			Name: "mask-" + tc.wantMask, Subnet: tc.cidr, StartIP: start, EndIP: end,
		})
		if err != nil {
			t.Fatalf("%s: CreateScope: %v", tc.cidr, err)
		}
		if sc.SubnetMask != tc.wantMask {
			t.Errorf("%s: SubnetMask = %q, want %q", tc.cidr, sc.SubnetMask, tc.wantMask)
		}
		read, err := m.GetScope(sc.ID)
		if err != nil {
			t.Fatalf("%s: GetScope: %v", tc.cidr, err)
		}
		if read.SubnetMask != tc.wantMask {
			t.Errorf("%s: stored SubnetMask = %q, want %q", tc.cidr, read.SubnetMask, tc.wantMask)
		}
	}
}

// An explicit mask still wins: the derivation is a default, not an override.
func TestAnExplicitMaskIsNotReplacedByTheCIDR(t *testing.T) {
	m := NewManager(newScopeDB(t))
	explicit := "255.255.255.128"
	sc, err := m.CreateScope(ScopeOptions{
		Name: "explicit", Subnet: "10.88.0.0/16", StartIP: "10.88.0.10", EndIP: "10.88.0.20",
		SubnetMask: &explicit,
	})
	if err != nil {
		t.Fatal(err)
	}
	if sc.SubnetMask != explicit {
		t.Fatalf("SubnetMask = %q, want the explicit %q", sc.SubnetMask, explicit)
	}
}

// firstHost and lastHost return the first and last address inside the network,
// which is what a scope's start_ip/end_ip must be.
func firstHost(n *net.IPNet) net.IP {
	ip := n.IP.Mask(n.Mask).To4()
	out := make(net.IP, len(ip))
	copy(out, ip)
	for i := len(out) - 1; i >= 0; i-- {
		out[i]++
		if out[i] != 0 {
			break
		}
	}
	return out
}

func lastHost(n *net.IPNet) net.IP {
	ip := n.IP.Mask(n.Mask).To4()
	out := make(net.IP, len(ip))
	for i := range out {
		out[i] = ip[i] | ^n.Mask[i]
	}
	for i := len(out) - 1; i >= 0; i-- {
		out[i]--
		if out[i] != 255 {
			break
		}
	}
	return out
}
