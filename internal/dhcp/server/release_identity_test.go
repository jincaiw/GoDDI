package server

import (
	"net"
	"testing"

	"github.com/insomniacslk/dhcp/dhcpv4"
)

// A RELEASE names the address it gives back in ciaddr. A client that reuses a
// MAC -- a VM cloned from another, a spoofed frame -- must not be able to free
// a binding the server holds for a different address under that MAC, because
// the address would go back into the pool while its real holder still believes
// it owns it.
func TestReleaseRefusesToFreeABindingItDidNotName(t *testing.T) {
	s, db := newDHCPTestServer(t)
	mac := testMAC(8)

	if _, err := db.Exec(`
		INSERT INTO dhcp_leases (id, scope_id, ip_address, mac_address, hostname, client_id,
			lease_start, lease_end, status, last_seen)
		VALUES ('held-lease', 'scope-1', '192.0.2.102', ?, 'host8', '',
			datetime('now'), datetime('now', '+1 hour'), 'active', datetime('now'))`,
		mac.String()); err != nil {
		t.Fatalf("seed binding: %v", err)
	}

	// The RELEASE claims a different address than the one the binding holds.
	msg, err := dhcpv4.New(
		dhcpv4.WithMessageType(dhcpv4.MessageTypeRelease),
		dhcpv4.WithHwAddr(mac),
		dhcpv4.WithClientIP(net.ParseIP("192.0.2.100")),
	)
	if err != nil {
		t.Fatalf("build RELEASE: %v", err)
	}
	if err := s.HandleRelease(msg); err == nil {
		t.Fatal("RELEASE for a different address was accepted")
	}

	var status string
	if err := db.QueryRow(`SELECT status FROM dhcp_leases WHERE id = 'held-lease'`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "active" {
		t.Fatalf("binding status = %q, want it left active", status)
	}
}

// The matching RELEASE is the normal case and must still work.
func TestReleaseOfTheNamedBindingStillWorks(t *testing.T) {
	s, db := newDHCPTestServer(t)
	mac := testMAC(9)

	if _, err := db.Exec(`
		INSERT INTO dhcp_leases (id, scope_id, ip_address, mac_address, hostname, client_id,
			lease_start, lease_end, status, last_seen)
		VALUES ('give-back', 'scope-1', '192.0.2.100', ?, 'host9', '',
			datetime('now'), datetime('now', '+1 hour'), 'active', datetime('now'))`,
		mac.String()); err != nil {
		t.Fatalf("seed binding: %v", err)
	}
	msg, err := dhcpv4.New(
		dhcpv4.WithMessageType(dhcpv4.MessageTypeRelease),
		dhcpv4.WithHwAddr(mac),
		dhcpv4.WithClientIP(net.ParseIP("192.0.2.100")),
	)
	if err != nil {
		t.Fatalf("build RELEASE: %v", err)
	}
	if err := s.HandleRelease(msg); err != nil {
		t.Fatalf("HandleRelease: %v", err)
	}
	var status string
	if err := db.QueryRow(`SELECT status FROM dhcp_leases WHERE id = 'give-back'`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "released" {
		t.Fatalf("binding status = %q, want released", status)
	}
}
