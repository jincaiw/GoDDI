package server

import (
	"net"
	"testing"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"
)

// R11-024: after a failover the client's T1 renewal may fail against the node
// that no longer owns it, and its T2 REBIND has to be answered by the node that
// does. Server-side both states carry the same wire shape -- ciaddr set, no
// server identifier, no requested address -- so what matters is that the owner
// answers and a non-owner stays silent rather than pretending to be the old
// address holder.
//
// The claim this test supports is deliberately narrow: it does not assert that
// the failover was seamless. It asserts the REBIND path behaves correctly for
// whichever node receives it, which is what lets a client recover.
func TestARebindIsAnsweredOnlyByTheCurrentOwner(t *testing.T) {
	// The owner answers.
	owner, db := newDHCPTestServer(t)
	owner.SetLeaseReplicator(&stubReplicator{bindable: true})

	const ip = "192.0.2.100"
	end := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	if _, err := db.Exec(`
		INSERT INTO dhcp_leases (id, scope_id, ip_address, mac_address, hostname, client_id,
			lease_start, lease_end, status, last_seen, generation)
		VALUES ('rebind-1', 'scope-1', ?, 'aa:bb:cc:dd:ee:11', 'held', '',
			datetime('now'), ?, 'active', datetime('now'), 1)`,
		ip, end.Format("2006-01-02T15:04:05Z")); err != nil {
		t.Fatal(err)
	}
	resp, err := owner.HandleRequest(
		renewingOutOfPoolRequest(t, testMAC(0x11), ip), "eth0", net.ParseIP(testServerIP))
	if err != nil {
		t.Fatalf("the owner returned an error on a REBIND: %v", err)
	}
	if resp == nil {
		t.Fatal("the owner did not answer a REBIND, so the client could not recover")
	}
	if resp.MessageType() != dhcpv4.MessageTypeAck {
		t.Fatalf("the owner answered a REBIND with %s, want ACK", resp.MessageType())
	}

	// The node that no longer owns it does not pretend: the same REBIND is
	// answered with nothing, and the stored end date does not move.
	nonOwner, db2 := newDHCPTestServer(t)
	nonOwner.SetLeaseReplicator(&stubReplicator{bindable: false})
	if _, err := db2.Exec(`
		INSERT INTO dhcp_leases (id, scope_id, ip_address, mac_address, hostname, client_id,
			lease_start, lease_end, status, last_seen, generation)
		VALUES ('rebind-2', 'scope-1', ?, 'aa:bb:cc:dd:ee:11', 'held', '',
			datetime('now'), ?, 'active', datetime('now'), 1)`,
		ip, end.Format("2006-01-02T15:04:05Z")); err != nil {
		t.Fatal(err)
	}
	resp2, err := nonOwner.HandleRequest(
		renewingOutOfPoolRequest(t, testMAC(0x11), ip), "eth0", net.ParseIP(testServerIP))
	if err != nil {
		t.Fatalf("the non-owner returned an error on a REBIND: %v", err)
	}
	if resp2 != nil {
		t.Fatalf("a node without ownership answered a REBIND with %s", resp2.MessageType())
	}
	var gotEnd time.Time
	if err := db2.QueryRow(`SELECT lease_end FROM dhcp_leases WHERE id = 'rebind-2'`).Scan(&gotEnd); err != nil {
		t.Fatal(err)
	}
	if !gotEnd.Equal(end) {
		t.Fatalf("a withheld REBIND moved the lease end from %s to %s",
			end.Format(time.RFC3339), gotEnd.UTC().Format(time.RFC3339))
	}
}
