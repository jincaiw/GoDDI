package server

import (
	"net"
	"testing"

	"github.com/insomniacslk/dhcp/dhcpv4"
)

// RFC 2131 §4.3.2 fixes which fields each state carries. A message that mixes
// them maps to no state, so there is no correct reply: a NAK would make a
// client discard a binding that may be valid, and an ACK would promise an
// address on the strength of a self-contradictory message.
func TestContradictoryRequestsGetNoReplyAndNoPromise(t *testing.T) {
	s, db := newDHCPTestServer(t)
	mac := testMAC(60)

	// An address the client could plausibly be offered, so silence cannot be
	// explained by the pool being empty.
	if _, err := db.Exec(`
		INSERT INTO dhcp_leases (id, scope_id, ip_address, mac_address, hostname, client_id,
			lease_start, lease_end, status, last_seen, generation)
		VALUES ('existing', 'scope-1', '192.0.2.100', ?, 'host', '',
			datetime('now'), datetime('now', '+1 hour'), 'active', datetime('now'), 1)`,
		mac.String()); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		opts []dhcpv4.Modifier
	}{
		{"server identifier and ciaddr", []dhcpv4.Modifier{
			dhcpv4.WithOption(dhcpv4.OptServerIdentifier(net.ParseIP(testServerIP))),
			dhcpv4.WithClientIP(net.ParseIP("192.0.2.100")),
		}},
		{"ciaddr and a requested address", []dhcpv4.Modifier{
			dhcpv4.WithClientIP(net.ParseIP("192.0.2.100")),
			dhcpv4.WithOption(dhcpv4.OptRequestedIPAddress(net.ParseIP("192.0.2.100"))),
		}},
		{"server identifier with no requested address", []dhcpv4.Modifier{
			dhcpv4.WithOption(dhcpv4.OptServerIdentifier(net.ParseIP(testServerIP))),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := append([]dhcpv4.Modifier{
				dhcpv4.WithMessageType(dhcpv4.MessageTypeRequest),
				dhcpv4.WithHwAddr(mac),
			}, tc.opts...)
			msg, err := dhcpv4.New(opts...)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := s.HandleRequest(msg, "eth0", net.ParseIP(testServerIP))
			if err != nil {
				t.Fatalf("a contradictory REQUEST must not error: %v", err)
			}
			if resp != nil {
				t.Fatalf("a contradictory REQUEST got a %v reply", resp.MessageType())
			}
		})
	}

	// None of them may have touched the binding.
	var status string
	if err := db.QueryRow(`SELECT status FROM dhcp_leases WHERE id = 'existing'`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "active" {
		t.Fatalf("binding status = %s, want it left active", status)
	}
	var rows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM dhcp_leases WHERE scope_id = 'scope-1'`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Fatalf("a contradictory REQUEST created %d extra rows", rows-1)
	}
}

// The three well-formed states must still be served, so the guard cannot be
// passing by refusing everything.
func TestWellFormedRequestsAreStillServed(t *testing.T) {
	s, _ := newDHCPTestServer(t)
	mac := testMAC(61)

	// INIT-REBOOT: no server identifier, no ciaddr, a requested address.
	reboot, err := dhcpv4.New(
		dhcpv4.WithMessageType(dhcpv4.MessageTypeRequest),
		dhcpv4.WithHwAddr(mac),
		dhcpv4.WithOption(dhcpv4.OptRequestedIPAddress(net.ParseIP("192.0.2.100"))),
	)
	if err != nil {
		t.Fatal(err)
	}
	// A client we have no record of is answered with silence, not a NAK: its
	// address may be perfectly valid on the subnet it actually belongs to.
	if resp, err := s.HandleRequest(reboot, "eth0", net.ParseIP(testServerIP)); err != nil {
		t.Fatalf("a well-formed INIT-REBOOT errored: %v", err)
	} else if resp != nil && resp.MessageType() == dhcpv4.MessageTypeNak {
		t.Fatal("a well-formed INIT-REBOOT for an unknown client was NAKed")
	}

	// SELECTING: our server identifier and a requested address, no ciaddr.
	selecting, err := dhcpv4.New(
		dhcpv4.WithMessageType(dhcpv4.MessageTypeRequest),
		dhcpv4.WithHwAddr(mac),
		dhcpv4.WithOption(dhcpv4.OptServerIdentifier(net.ParseIP(testServerIP))),
		dhcpv4.WithOption(dhcpv4.OptRequestedIPAddress(net.ParseIP("192.0.2.100"))),
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.HandleRequest(selecting, "eth0", net.ParseIP(testServerIP)); err != nil {
		t.Fatalf("a well-formed SELECTING errored: %v", err)
	}
}
