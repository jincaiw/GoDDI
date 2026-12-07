package server

import (
	"net"
	"testing"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"
)

// A renewal must never take time away from a binding that was already
// promised. The operator may have shortened the scope's lease time -- the
// acceptance case lowers a 7-day maximum to 1 day -- but a client holding a
// longer binding has already been told it has that time, and another client
// may be held out of the address because of it. Applying the new, shorter
// value on RENEW would silently rewrite an outstanding commitment.
func TestRenewingNeverShortensAnExistingCommitment(t *testing.T) {
	s, db := newDHCPTestServer(t)
	mac := testMAC(7)

	// The scope's configured lease is one hour. This binding still has two
	// hours to run from an earlier, longer configuration.
	if _, err := db.Exec(`
		INSERT INTO dhcp_leases (id, scope_id, ip_address, mac_address, hostname, client_id,
			lease_start, lease_end, status, last_seen)
		VALUES ('long-lease', 'scope-1', '192.0.2.101', ?, 'host7', '',
			datetime('now'), datetime('now', '+2 hours'), 'active', datetime('now'))`,
		mac.String()); err != nil {
		t.Fatalf("seed binding: %v", err)
	}

	msg, err := dhcpv4.New(
		dhcpv4.WithMessageType(dhcpv4.MessageTypeRequest),
		dhcpv4.WithHwAddr(mac),
		dhcpv4.WithClientIP(net.ParseIP("192.0.2.101")),
	)
	if err != nil {
		t.Fatalf("build RENEWING REQUEST: %v", err)
	}
	resp, err := s.HandleRequest(msg, "eth0", net.ParseIP(testServerIP))
	if err != nil {
		t.Fatalf("HandleRequest: %v", err)
	}
	if resp == nil || resp.MessageType() != dhcpv4.MessageTypeAck {
		t.Fatalf("expected an ACK, got %v", resp)
	}

	var end string
	if err := db.QueryRow(`SELECT lease_end FROM dhcp_leases WHERE id = 'long-lease'`).Scan(&end); err != nil {
		t.Fatalf("read lease_end: %v", err)
	}
	expires, err := time.Parse("2006-01-02T15:04:05Z", end)
	if err != nil {
		t.Fatalf("parse lease_end %q: %v", end, err)
	}
	if remaining := time.Until(expires); remaining < 110*time.Minute {
		t.Fatalf("renew shortened a 2-hour commitment to %s (%.0f minutes left)", end, remaining.Minutes())
	}
	if got := resp.IPAddressLeaseTime(0); got < 110*time.Minute {
		t.Errorf("ACK lease time %s is shorter than the outstanding commitment", got)
	}
}

// The same rule has to hold on the SELECTING path: a client that re-requests
// the address it already holds is re-committing an existing promise, and a
// shortened scope lease must not silently take time away from it.
func TestSelectingTheHeldAddressNeverShortensIt(t *testing.T) {
	s, db := newDHCPTestServer(t)
	mac := testMAC(10)

	if _, err := db.Exec(`
		INSERT INTO dhcp_leases (id, scope_id, ip_address, mac_address, hostname, client_id,
			lease_start, lease_end, status, last_seen)
		VALUES ('held-select', 'scope-1', '192.0.2.102', ?, 'host10', '',
			datetime('now'), datetime('now', '+2 hours'), 'active', datetime('now'))`,
		mac.String()); err != nil {
		t.Fatalf("seed binding: %v", err)
	}
	msg, err := dhcpv4.New(
		dhcpv4.WithMessageType(dhcpv4.MessageTypeRequest),
		dhcpv4.WithHwAddr(mac),
		dhcpv4.WithOption(dhcpv4.OptRequestedIPAddress(net.ParseIP("192.0.2.102"))),
		dhcpv4.WithOption(dhcpv4.OptServerIdentifier(net.ParseIP(testServerIP))),
	)
	if err != nil {
		t.Fatalf("build SELECTING REQUEST: %v", err)
	}
	resp, err := s.HandleRequest(msg, "eth0", net.ParseIP(testServerIP))
	if err != nil {
		t.Fatalf("HandleRequest: %v", err)
	}
	if resp == nil || resp.MessageType() != dhcpv4.MessageTypeAck {
		t.Fatalf("expected an ACK, got %v", resp)
	}
	if got := resp.IPAddressLeaseTime(0); got < 110*time.Minute {
		t.Errorf("ACK lease time %s is shorter than the 2-hour commitment", got)
	}
}
