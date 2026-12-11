package server

import (
	"net"
	"testing"
	"time"
)

// R9-013: only a node that has continuously been the legal owner may extend a
// commitment.
//
// A renewal looks harmless because the client already holds the address, but it
// is a promise with a new end date. A node that lost ownership -- paused for
// lack of a second copy, or superseded by a newer owner epoch -- must not
// extend one, or a client ends up holding a lease the real owner never granted
// and cannot take back.
func TestARenewalIsWithheldWithoutContinuousOwnership(t *testing.T) {
	s, db := newDHCPTestServer(t)
	// The node cannot bind: this is the paused/superseded condition.
	s.SetLeaseReplicator(&stubReplicator{bindable: false})

	const ip = "192.0.2.100"
	end := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	if _, err := db.Exec(`
		INSERT INTO dhcp_leases (id, scope_id, ip_address, mac_address, hostname, client_id,
			lease_start, lease_end, status, last_seen, generation)
		VALUES ('renew-owned', 'scope-1', ?, 'aa:bb:cc:dd:ee:78', 'held', '',
			datetime('now'), ?, 'active', datetime('now'), 1)`,
		ip, end.Format("2006-01-02T15:04:05Z")); err != nil {
		t.Fatal(err)
	}

	resp, err := s.HandleRequest(
		renewingOutOfPoolRequest(t, testMAC(0x78), ip), "eth0", net.ParseIP(testServerIP))
	if err != nil {
		t.Fatalf("a renewal returned an error rather than staying silent: %v", err)
	}
	if resp != nil {
		t.Fatalf("a renewal was answered (%s) by a node without continuous ownership",
			resp.MessageType())
	}

	// The silence has to be real: an ACK that was merely not sent must not have
	// extended the row either, or the client would keep an address whose end
	// date the owner never agreed to.
	var gotEnd time.Time
	if err := db.QueryRow(`SELECT lease_end FROM dhcp_leases WHERE id = 'renew-owned'`).Scan(&gotEnd); err != nil {
		t.Fatal(err)
	}
	if !gotEnd.Equal(end) {
		t.Fatalf("the lease end moved from %s to %s during a withheld renewal",
			end.Format(time.RFC3339), gotEnd.UTC().Format(time.RFC3339))
	}
}

// The control: the same renewal is answered when the node does own the lease.
// Without this the case above would also pass if renewals were broken outright.
func TestTheSameRenewalIsAnsweredWhenOwnershipHolds(t *testing.T) {
	s, db := newDHCPTestServer(t)
	s.SetLeaseReplicator(&stubReplicator{bindable: true})

	const ip = "192.0.2.101"
	end := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	if _, err := db.Exec(`
		INSERT INTO dhcp_leases (id, scope_id, ip_address, mac_address, hostname, client_id,
			lease_start, lease_end, status, last_seen, generation)
		VALUES ('renew-owner', 'scope-1', ?, 'aa:bb:cc:dd:ee:79', 'held', '',
			datetime('now'), ?, 'active', datetime('now'), 1)`,
		ip, end.Format("2006-01-02T15:04:05Z")); err != nil {
		t.Fatal(err)
	}

	resp, err := s.HandleRequest(
		renewingOutOfPoolRequest(t, testMAC(0x79), ip), "eth0", net.ParseIP(testServerIP))
	if err != nil {
		t.Fatalf("an owned renewal returned an error: %v", err)
	}
	if resp == nil {
		t.Fatal("an owned renewal was not answered, so the withheld case above proves nothing")
	}
}
