package server

import (
	"net"
	"testing"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/jincaiw/GoDDI/internal/dhcp/lease"
)

// A REQUEST naming another server gets no reply, and this server's offer hold
// for that transaction is withdrawn: the client chose somebody else, so the
// address must not stay reserved for it until the hold expires.
func TestSelectingAnotherServerWithdrawsOnlyThisTransaction(t *testing.T) {
	s, db := newDHCPTestServer(t)
	mac := testMAC(50)

	// Two concurrent offers from the same client, different transactions.
	for _, row := range []struct{ id, ip, xid string }{
		{"offer-a", "192.0.2.100", "0x11111111"},
		{"offer-b", "192.0.2.101", "0x22222222"},
	} {
		if _, err := db.Exec(`
			INSERT INTO dhcp_leases (id, scope_id, ip_address, mac_address, hostname, client_id,
				lease_start, lease_end, status, last_seen, generation, xid)
			VALUES (?, 'scope-1', ?, ?, 'host', '', datetime('now'), datetime('now', '+2 minutes'),
				'offered', datetime('now'), 0, ?)`,
			row.id, row.ip, mac.String(), row.xid); err != nil {
			t.Fatal(err)
		}
	}
	// A binding the client already holds must survive untouched.
	if _, err := db.Exec(`
		INSERT INTO dhcp_leases (id, scope_id, ip_address, mac_address, hostname, client_id,
			lease_start, lease_end, status, last_seen, generation)
		VALUES ('held-lease', 'scope-1', '192.0.2.102', ?, 'host', '',
			datetime('now'), datetime('now', '+1 hour'), 'active', datetime('now'), 1)`,
		mac.String()); err != nil {
		t.Fatal(err)
	}

	msg, err := dhcpv4.New(
		dhcpv4.WithMessageType(dhcpv4.MessageTypeRequest),
		dhcpv4.WithHwAddr(mac),
		dhcpv4.WithOption(dhcpv4.OptRequestedIPAddress(net.ParseIP("192.0.2.100"))),
		dhcpv4.WithOption(dhcpv4.OptServerIdentifier(net.ParseIP("203.0.113.9"))),
		dhcpv4.WithTransactionID(dhcpv4.TransactionID{0x11, 0x11, 0x11, 0x11}),
	)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := s.HandleRequest(msg, "eth0", net.ParseIP(testServerIP))
	if err != nil {
		t.Fatal(err)
	}
	if resp != nil {
		t.Fatalf("a REQUEST naming another server got a reply: %v", resp.MessageType())
	}

	statusOf := func(id string) string {
		t.Helper()
		var st string
		if err := db.QueryRow(`SELECT status FROM dhcp_leases WHERE id = ?`, id).Scan(&st); err != nil {
			t.Fatal(err)
		}
		return st
	}
	if got := statusOf("offer-a"); got != string(lease.LeaseStatusReleased) {
		t.Fatalf("this transaction's offer = %s, want released", got)
	}
	if got := statusOf("offer-b"); got != string(lease.LeaseStatusOffered) {
		t.Fatalf("the other transaction's offer = %s, want it left offered", got)
	}
	if got := statusOf("held-lease"); got != string(lease.LeaseStatusActive) {
		t.Fatalf("the existing binding = %s, want it left active", got)
	}
}

// A REQUEST naming our own server is the normal path and must not withdraw
// anything.
func TestSelectingOurOwnServerWithdrawsNothing(t *testing.T) {
	s, db := newDHCPTestServer(t)
	mac := testMAC(51)
	if _, err := db.Exec(`
		INSERT INTO dhcp_leases (id, scope_id, ip_address, mac_address, hostname, client_id,
			lease_start, lease_end, status, last_seen, generation, xid)
		VALUES ('our-offer', 'scope-1', '192.0.2.100', ?, 'host', '',
			datetime('now'), datetime('now', '+2 minutes'), 'offered', datetime('now'), 0, '0x33333333')`,
		mac.String()); err != nil {
		t.Fatal(err)
	}
	msg, err := dhcpv4.New(
		dhcpv4.WithMessageType(dhcpv4.MessageTypeRequest),
		dhcpv4.WithHwAddr(mac),
		dhcpv4.WithOption(dhcpv4.OptRequestedIPAddress(net.ParseIP("192.0.2.100"))),
		dhcpv4.WithOption(dhcpv4.OptServerIdentifier(net.ParseIP(testServerIP))),
		dhcpv4.WithTransactionID(dhcpv4.TransactionID{0x33, 0x33, 0x33, 0x33}),
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.HandleRequest(msg, "eth0", net.ParseIP(testServerIP)); err != nil {
		t.Fatal(err)
	}
	var status string
	if err := db.QueryRow(`SELECT status FROM dhcp_leases WHERE id = 'our-offer'`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status == string(lease.LeaseStatusReleased) {
		t.Fatal("our own offer was withdrawn when the client selected us")
	}
}
