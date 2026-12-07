package server

import (
	"context"
	"net"
	"testing"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/jincaiw/GoDDI/internal/dhcp/lease"
)

// replica is a second copy that is not allowed to promise anything.
type replica struct{ mayBind bool }

func (r *replica) MayBind() bool { return r.mayBind }
func (r *replica) Confirm(context.Context, *lease.Lease) error {
	return nil
}
func (r *replica) Replicate(*lease.Lease) {}

// R12-006: a node that is not the owner must answer nothing and write nothing.
// A phantom lease -- a binding that was never promised to anybody -- occupies
// an address the pool cannot hand out for as long as the pair is broken.
func TestANodeWithoutAuthorityStaysSilentAndWritesNothing(t *testing.T) {
	s, db := newDHCPTestServer(t)
	s.SetLeaseReplicator(&replica{mayBind: false})
	mac := testMAC(80)

	msg, err := dhcpv4.New(
		dhcpv4.WithMessageType(dhcpv4.MessageTypeRequest),
		dhcpv4.WithHwAddr(mac),
		dhcpv4.WithOption(dhcpv4.OptServerIdentifier(net.ParseIP(testServerIP))),
		dhcpv4.WithOption(dhcpv4.OptRequestedIPAddress(net.ParseIP("192.0.2.100"))),
	)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := s.HandleRequest(msg, "eth0", net.ParseIP(testServerIP))
	if err != nil {
		t.Fatalf("a node without authority must not error: %v", err)
	}
	if resp != nil {
		t.Fatalf("a node without authority replied %v", resp.MessageType())
	}
	if resp != nil && resp.Options.Get(dhcpv4.OptionIPAddressLeaseTime) != nil {
		t.Fatal("a node without authority returned a v4 lease time")
	}

	var rows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM dhcp_leases WHERE scope_id = 'scope-1'`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("a node without authority wrote %d lease rows", rows)
	}
}

// The same request on a node that may bind is served, so the guard cannot be
// passing by refusing everything.
func TestTheOwnerStillAnswers(t *testing.T) {
	s, db := newDHCPTestServer(t)
	s.SetLeaseReplicator(&replica{mayBind: true})
	mac := testMAC(81)

	msg, err := dhcpv4.New(
		dhcpv4.WithMessageType(dhcpv4.MessageTypeRequest),
		dhcpv4.WithHwAddr(mac),
		dhcpv4.WithOption(dhcpv4.OptServerIdentifier(net.ParseIP(testServerIP))),
		dhcpv4.WithOption(dhcpv4.OptRequestedIPAddress(net.ParseIP("192.0.2.100"))),
	)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := s.HandleRequest(msg, "eth0", net.ParseIP(testServerIP))
	if err != nil {
		t.Fatal(err)
	}
	if resp == nil {
		t.Fatal("the owner stayed silent")
	}
	var rows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM dhcp_leases WHERE scope_id = 'scope-1'`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows == 0 {
		t.Fatal("the owner wrote no lease")
	}
}
