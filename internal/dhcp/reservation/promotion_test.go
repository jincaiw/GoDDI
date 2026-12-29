package reservation

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
)

func TestPromoteLeasePinsIdentityAndIsIdempotent(t *testing.T) {
	control := identityTestDB(t)
	live := identityTestDB(t)
	control.SetMaxOpenConns(1)
	live.SetMaxOpenConns(1)
	_, err := live.Exec(`INSERT INTO dhcp_leases(id,scope_id,ip_address,mac_address,hostname,client_id,lease_start,lease_end,status,last_seen,generation)
 VALUES('l','s1','192.0.2.11','02:00:00:00:00:01','host','0102',datetime('now'),datetime('now','+1 hour')||' +0000 UTC','active',datetime('now'),1)`)
	if err != nil {
		t.Fatal(err)
	}
	m := NewManager(control)
	preview := func() *Promotion {
		t.Helper()
		p, err := m.Promote(t.Context(), live, "l", "")
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	if p := preview(); p.State != "ready" || p.ReservationID != "" || p.Lease.ClientID != "0102" {
		t.Fatalf("preview=%+v", p)
	}
	old := preview()
	if _, err := live.Exec("UPDATE dhcp_leases SET generation=2,client_id='0103' WHERE id='l'"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Promote(t.Context(), live, "l", old.Digest); !errors.Is(err, ErrBindingChanged) {
		t.Fatalf("old preview accepted: %v", err)
	}
	next := preview()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			p, err := m.Promote(t.Context(), live, "l", next.Digest)
			if err != nil || p.State != "submitted" || p.ReservationID == "" {
				t.Errorf("commit=%+v err=%v", p, err)
			}
		})
	}
	wg.Wait()
	var n int
	if err := control.QueryRow("SELECT COUNT(*) FROM dhcp_reservations").Scan(&n); err != nil || n != 1 {
		t.Fatalf("count=%d %v", n, err)
	}
	if err := live.QueryRow("SELECT COUNT(*) FROM dhcp_leases WHERE status='active' AND generation=2 AND client_id='0103'").Scan(&n); err != nil || n != 1 {
		t.Fatalf("lease changed %d %v", n, err)
	}
	ident, err := NewIdentity(IdentityClientID, "0103")
	if err != nil {
		t.Fatal(err)
	}
	res, err := m.GetScopedReservation("s1", ident)
	if err != nil || res == nil || res.Hostname != "host" || res.IPAddress != "192.0.2.11" {
		t.Fatalf("binding %+v %v", res, err)
	}
	if other, err := m.GetLegacyReservationByScopeMAC("s1", res.MACAddress); err != nil || other != nil {
		t.Fatalf("unscoped fallback %+v %v", other, err)
	}
	if err := m.DeleteReservation(res.ID); err != nil {
		t.Fatal(err)
	}
	if stale, err := m.GetScopedReservation("s1", ident); err != nil || stale != nil {
		t.Fatalf("stale identity %+v %v", stale, err)
	}
	if _, err := m.CreateReservation("s1", "192.0.2.11", "02:00:00:00:00:02", "other", ReservationOptions{}); err != nil {
		t.Fatal(err)
	}
	if p := preview(); p.State != "conflict" {
		t.Fatal(p)
	}
	if _, err := m.Promote(t.Context(), live, "l", next.Digest); !errors.Is(err, ErrDuplicate) {
		t.Fatal(err)
	}
	if _, err := live.Exec("UPDATE dhcp_leases SET lease_end=datetime('now','-1 minute')"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Promote(t.Context(), live, "l", next.Digest); !errors.Is(err, ErrBindingChanged) {
		t.Fatal(err)
	}
}

func TestLeaseSnapshotReservesOnlyWhileCommitting(t *testing.T) {
	db := identityTestDB(t)
	db.SetMaxOpenConns(2)
	ctx := t.Context()
	other, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err = other.ExecContext(ctx, "PRAGMA busy_timeout=1"); err != nil {
		t.Fatal(err)
	}
	canWrite := func(want bool) {
		t.Helper()
		_, err := other.ExecContext(ctx, "BEGIN IMMEDIATE")
		if err == nil {
			if _, err := other.ExecContext(ctx, "ROLLBACK"); err != nil {
				t.Fatal(err)
			}
		}
		if (err == nil) != want || err != nil && !strings.Contains(err.Error(), "locked") {
			t.Fatalf("expected writer available=%v, got %v", want, err)
		}
	}
	for _, commit := range []bool{false, true} {
		func() {
			request, cancel := context.WithCancel(ctx)
			defer cancel()
			view, release, err := OpenLeaseSnapshot(request, db, commit)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			var rows int
			if err := view.QueryRowContext(request, "SELECT count(*) FROM dhcp_leases").Scan(&rows); err != nil {
				t.Fatal(err)
			}
			canWrite(!commit)
			cancel()
		}()
		canWrite(true)
		if inUse := db.Stats().InUse; inUse != 1 {
			t.Fatalf("unreleased owner connection: %d in use", inUse)
		}
	}
}
