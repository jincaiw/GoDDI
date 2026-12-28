package server6

import (
	"database/sql"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv6"
	"github.com/jincaiw/GoDDI/internal/dhcp/v6pool"
)

func dualPools(t *testing.T) (*sql.DB, *sql.DB, *SQLStore) {
	t.Helper()
	c, dp := newSQLTestDB(t, "control"), newSQLTestDB(t, "leases")
	applyControlMigrations(t, c)
	applyDataplaneMigrations(t, dp)
	_, err := c.Exec(`INSERT INTO dhcp_scopes(id,name,subnet,start_ip,end_ip,lease_time,enabled)
 VALUES('east','east','2001:db8:1::/48','2001:db8:1::1','2001:db8:1::20',3600,1);
 INSERT INTO dhcp_v6_pools(id,scope_id,kind,start_ip,end_ip,delegated_prefix_length,enabled)
 VALUES ('na-east','east','address','2001:db8:1::10','2001:db8:1::20',NULL,1),
 ('pd-east','east','prefix_delegation','2001:db8:1:100::','2001:db8:1:200::',56,1);`)
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewSQLStore(c, dp)
	if err != nil {
		t.Fatal(err)
	}
	return c, dp, s
}

func TestSameIAIDPersistsBothKinds(t *testing.T) {
	_, dp, store := dualPools(t)
	s := testServer(t, store)
	msg := request(t, clientDUID(t), s.ID.DUID, dhcpv6.MessageTypeRequest)
	wire, err := dhcpv6.FromBytes(msg.ToBytes())
	if err != nil {
		t.Fatal(err)
	}
	reply, err := s.Handle(wire)
	if err != nil || reply == nil {
		t.Fatal(reply, err)
	}
	var n, valid int
	err = dp.QueryRow(`SELECT count(*),sum(scope_id='east' AND ((ia_kind='na' AND address='2001:db8:1::10' AND prefix_len=128)
 OR (ia_kind='pd' AND address='2001:db8:1:100::' AND prefix_len=56))) FROM dhcp_v6_bindings WHERE iaid=7 AND status='active'`).Scan(&n, &valid)
	if err != nil || n != 2 || valid != 2 {
		t.Fatalf("active=%d valid_scope_and_resource=%d error=%v", n, valid, err)
	}
}

func TestNoNAInsideTailOfDelegatedPrefix(t *testing.T) {
	c, dp, s := dualPools(t)
	if _, err := c.Exec(`INSERT INTO dhcp_v6_pools(id,scope_id,kind,start_ip,end_ip,enabled)
 VALUES('overlap','east','address','2001:db8:1:2ff::10','2001:db8:1:2ff::ff',1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := NewSQLStore(c, dp); !errors.Is(err, v6pool.ErrOverlap) {
		t.Errorf("overlapping pools accepted: %v", err)
	}
	if _, err := c.Exec("DELETE FROM dhcp_v6_pools WHERE id='overlap'"); err != nil {
		t.Fatal(err)
	}
	if _, err := dp.Exec(`INSERT INTO dhcp_v6_bindings(id,scope_id,address,prefix_len,duid,iaid,ia_kind,lease_start,valid_end,preferred_end,status)
 VALUES('other','west','2001:db8:1:1ff::7',128,'BB',73,'na',datetime('now'),datetime('now','+1 hour'),datetime('now','+30 minutes'),'active')`); err != nil {
		t.Fatal(err)
	}
	err := s.Commit(Binding{Address: net.ParseIP("2001:db8:1:100::"), PrefixLen: 56, Kind: "pd", DUID: []byte{42}, Valid: time.Hour})
	if !errors.Is(err, ErrAddressHeld) {
		t.Errorf("accepted a prefix containing another binding: %v", err)
	}
}

func TestConcurrentPDCommitAndCrossSpaceRefusal(t *testing.T) {
	control, dp, s := dualPools(t)
	// Use the same single-writer connection limits as dataplane.Open.
	dp.SetMaxOpenConns(1)
	control.SetMaxOpenConns(1)
	b := Binding{Address: net.ParseIP("2001:db8:1:100::"), PrefixLen: 56, Kind: "pd", Valid: time.Hour}
	start := make(chan struct{})
	results := make(chan error, 16)
	for i := 1; i <= 16; i++ {
		go func() {
			item := b
			item.DUID = []byte{byte(i)}
			<-start
			results <- s.Commit(item)
		}()
	}
	close(start)
	success, denied := 0, 0
	for i := 0; i < 16; i++ {
		err := <-results
		switch {
		case err == nil:
			success++
		case errors.Is(err, ErrAddressHeld):
			denied++
		default:
			t.Error(err)
		}
	}
	if success != 1 || denied != 15 {
		t.Fatal(success, denied)
	}
	if _, err := control.Exec(`INSERT INTO ipam_spaces(id,name) VALUES('a','alpha'),('b','beta');
 INSERT INTO ipam_subnets(id,name,space_id,cidr) VALUES('a1','a1','a','2001:db8:1::/48'),('b1','b1','b','2001:db8:1:2ff::/64')`); err != nil {
		t.Fatal(err)
	}
	if _, err := NewSQLStore(control, dp); !errors.Is(err, ErrAmbiguousSpace) {
		t.Fatal("ambiguous R3 pool was accepted", err)
	}
}

func TestReservationKeepsWholeDelegationAndChecksScope(t *testing.T) {
	control, _, s := dualPools(t)
	id := [4]byte{1, 2, 3, 4}
	duid := clientDUID(t).ToBytes()
	_, err := control.Exec(`INSERT INTO dhcp_reservation_identity(reservation_id,scope_id,identity_type,client_key,ip_address,enabled)
 VALUES('reserve','east','duid_iaid_pd',?,'2001:db8:1:100::',1)`, clientIdentity(duid, id))
	if err != nil {
		t.Fatal(err)
	}
	pinned, err := s.Held(duid, id, "pd")
	if err != nil || pinned == nil || pinned.PrefixLen != 56 || pinned.Address.String() != "2001:db8:1:100::" {
		t.Fatal(pinned, err)
	}
	next, err := s.NextPrefix([]byte{11}, id, nil)
	if err != nil || next.String() != "2001:db8:1:200::/56" {
		t.Fatal(next, err)
	}
	pinned.Valid = time.Hour
	if err = s.Commit(*pinned); err != nil {
		t.Fatal(err)
	}
	if err = s.Scoped("na-east").Release(duid, id, "pd"); err != nil {
		t.Fatal(err)
	}
	var count int
	if err = s.DB.QueryRow("SELECT COUNT(*) FROM dhcp_v6_bindings WHERE status='active' AND pool_id='pd-east'").Scan(&count); err != nil || count != 1 {
		t.Fatal(count, err)
	}
	if _, err = control.Exec("UPDATE dhcp_scopes SET enabled=0"); err != nil {
		t.Fatal(err)
	}
	disabled, err := NewSQLStore(control, s.DB)
	if err != nil || disabled.onInterface("lo") != nil {
		t.Fatal(disabled, err)
	}
}
