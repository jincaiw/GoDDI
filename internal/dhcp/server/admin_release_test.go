package server

import (
	"testing"
	"time"

	"github.com/jincaiw/GoDDI/internal/dhcp/lease"
)

// Releasing a still-valid lease from management must not put the address back
// into the pool: the client was told it owned the address until lease_end, and
// a second client would then be handed an address the first still believes it
// holds.
func TestAdminReleaseQuarantinesAStillValidLease(t *testing.T) {
	s, db := newDHCPTestServer(t)
	end := time.Now().UTC().Add(time.Hour).Format("2006-01-02T15:04:05Z")
	if _, err := db.Exec(`
		INSERT INTO dhcp_leases (id, scope_id, ip_address, mac_address, hostname, client_id,
			lease_start, lease_end, status, last_seen, generation)
		VALUES ('admin-release', 'scope-1', '192.0.2.100', 'aa:bb:cc:dd:ee:64', 'held', '',
			datetime('now'), ?, 'active', datetime('now'), 1)`, end); err != nil {
		t.Fatal(err)
	}
	if err := s.ReleaseLeaseFromManagement("admin-release"); err != nil {
		t.Fatalf("ReleaseLeaseFromManagement: %v", err)
	}
	var status string
	if err := db.QueryRow(`SELECT status FROM dhcp_leases WHERE id = 'admin-release'`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != string(lease.LeaseStatusConflict) {
		t.Fatalf("status = %s, want quarantine (conflict)", status)
	}
	next, err := s.leaseMgr.FindAvailableIP("scope-1")
	if err != nil {
		t.Fatal(err)
	}
	if next == "192.0.2.100" {
		t.Fatal("the quarantined address was offered again immediately")
	}
}

// An already-expired promise can be released normally; quarantining it would
// keep an address out of service for an hour for no reason.
func TestAdminReleaseOfAnExpiredLeaseFreesIt(t *testing.T) {
	s, db := newDHCPTestServer(t)
	end := time.Now().UTC().Add(-time.Hour).Format("2006-01-02T15:04:05Z")
	if _, err := db.Exec(`
		INSERT INTO dhcp_leases (id, scope_id, ip_address, mac_address, hostname, client_id,
			lease_start, lease_end, status, last_seen, generation)
		VALUES ('expired-release', 'scope-1', '192.0.2.101', 'aa:bb:cc:dd:ee:65', 'gone', '',
			datetime('now', '-2 hours'), ?, 'active', datetime('now'), 1)`, end); err != nil {
		t.Fatal(err)
	}
	if err := s.ReleaseLeaseFromManagement("expired-release"); err != nil {
		t.Fatalf("ReleaseLeaseFromManagement: %v", err)
	}
	var status string
	if err := db.QueryRow(`SELECT status FROM dhcp_leases WHERE id = 'expired-release'`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != string(lease.LeaseStatusReleased) {
		t.Fatalf("status = %s, want released", status)
	}
}
