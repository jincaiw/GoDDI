package server

import (
	"net"
	"testing"

	"github.com/insomniacslk/dhcp/dhcpv4"
)

// An INFORM is a configuration query, not an allocation. It must answer with
// the scope's facts but create no lease, offer or durable promise: a client
// that only asked for the DNS servers must not receive an address commitment.
func TestInformReturnsConfigurationWithoutAnyLeasePromise(t *testing.T) {
	s, db := newDHCPTestServer(t)
	mac := testMAC(20)
	if _, err := db.Exec(`
		UPDATE dhcp_scopes SET dns_servers = '192.0.2.53', router = '192.0.2.1',
			subnet_mask = '255.255.255.0'
		WHERE id = 'scope-1'`); err != nil {
		t.Fatal(err)
	}
	msg, err := dhcpv4.New(
		dhcpv4.WithMessageType(dhcpv4.MessageTypeInform),
		dhcpv4.WithHwAddr(mac),
		dhcpv4.WithClientIP(net.ParseIP("192.0.2.50")),
	)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := s.HandleInform(msg, "eth0", net.ParseIP(testServerIP))
	if err != nil {
		t.Fatalf("HandleInform: %v", err)
	}
	if resp == nil || resp.MessageType() != dhcpv4.MessageTypeAck {
		t.Fatalf("INFORM response = %v, want ACK", resp)
	}
	if resp.Options.Get(dhcpv4.OptionIPAddressLeaseTime) != nil {
		t.Fatal("INFORM ACK returned a lease time")
	}
	if resp.YourIPAddr != nil && !resp.YourIPAddr.IsUnspecified() {
		t.Fatalf("INFORM ACK assigned yiaddr %s", resp.YourIPAddr)
	}
	var leases int
	if err := db.QueryRow(`SELECT COUNT(*) FROM dhcp_leases WHERE scope_id = 'scope-1'`).Scan(&leases); err != nil {
		t.Fatal(err)
	}
	if leases != 0 {
		t.Fatalf("INFORM created %d lease rows", leases)
	}
}
