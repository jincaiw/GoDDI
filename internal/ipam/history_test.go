package ipam

import (
	"encoding/json"
	"fmt"
	"github.com/jincaiw/GoDDI/internal/ipam/address"
	"testing"
	"time"
)

func TestAddressEvidenceIsScopedAndTimeBound(t *testing.T) {
	db := newTestDB(t)
	const ip = "192.0.2.8"
	for _, space := range []string{"east", "west"} {
		seedSpaceAndSubnet(t, db, space, "sn-"+space, "192.0.2.0/24")
		seedAddress(t, db, space, space, "sn-"+space, ip, address.StatusDHCP)
	}
	at := time.Date(2025, 7, 1, 0, 0, 0, 0, time.UTC)
	for n, seed := range []struct{ space, host, action, status string }{
		{"east", "alice", "bind", "done"}, {"east", "alice", "release", "done"},
		{"east", "bob", "bind", "done"}, {"west", "cindy", "bind", "done"},
		{"east", "not-verified", "bind", "pending"}, {"east", "failed", "bind", "failed"},
	} {
		data, err := json.Marshal(LeaseObservationFact{Action: seed.action, ScopeID: "pool-" + seed.space, IP: ip, SpaceID: seed.space, Hostname: seed.host})
		if err != nil {
			t.Fatal(err)
		}
		_, err = db.Exec(`INSERT INTO dhcp_ipam_observation_events(event_id,version,entity,action,generation,sequence,source,occurred_at,payload_version,payload,status)
     VALUES(?,1,'dhcp_lease',?,1,?,'dhcp',?,1,?,?)`, fmt.Sprint(n), seed.action, n+1, at.Add(time.Duration(n)*time.Minute).Format(time.RFC3339Nano), string(data), seed.status)
		if err != nil {
			t.Fatal(err)
		}
	}
	linkage := NewLinkage(db)
	for _, test := range []struct {
		space         string
		minutes, want int
		host, action  string
	}{
		{"east", -1, 0, "", ""}, {"east", 0, 1, "alice", "bind"}, {"east", 1, 2, "alice", "release"}, {"east", 6, 3, "bob", "bind"}, {"west", 6, 1, "cindy", "bind"},
	} {
		got, err := linkage.AddressEvents(t.Context(), test.space, ip, at.Add(time.Duration(test.minutes)*time.Minute))
		if err != nil || len(got) != test.want || len(got) > 0 && (got[0].Hostname != test.host || got[0].Action != test.action || got[0].Source != "dhcp") {
			t.Fatalf("%+v got=%+v err=%v", test, got, err)
		}
	}
	manager := address.NewManager(db)
	if _, err := manager.UpdateAddress("east", address.AddressOptions{Owner: "ops", Hostname: "new", Actor: "operator"}); err != nil {
		t.Fatal(err)
	}
	if p, err := linkage.PlanAt(t.Context(), "east", ip, at); err != nil || p != nil {
		t.Fatalf("backfilled owner: %+v %v", p, err)
	}
	if p, err := linkage.PlanAt(t.Context(), "east", ip, time.Now()); err != nil || p == nil || p.Owner != "ops" || p.ChangedBy != "operator" {
		t.Fatalf("missing owner: %+v %v", p, err)
	}
	seedZone(t, db, "zone", "east.example.")
	if _, err := db.Exec(`INSERT INTO dns_zone_changes(id,zone_id,serial,change_type,name,type,value,created_at)
 VALUES ('a','zone',1,'add','host','A',?,'2025-07-01 00:00:00'),('b','zone',2,'add','8.2.0.192.in-addr.arpa.','PTR','host.east.example.','2025-07-01 00:01:00')`, ip); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		changes, err := linkage.PublicationChanges(t.Context(), ip, at.Add(time.Duration(i-1)*time.Minute))
		if err != nil || len(changes) != i {
			t.Fatalf("DNS: %d %+v %v", i, changes, err)
		}
	}
}

func TestAddressSearchBeyondClientWindow(t *testing.T) {
	db := newTestDB(t)
	for n := range 101 {
		seedSpaceAndSubnet(t, db, "east", fmt.Sprint(n), fmt.Sprintf("10.%d.0.0/23", n))
	}
	for i := 1; i <= 510; i++ {
		seedAddress(t, db, fmt.Sprint(i), "east", "100", fmt.Sprintf("10.100.%d.%d", i/256, i%256), address.StatusStatic)
	}
	if _, err := db.Exec(`UPDATE ipam_addresses SET mac_address='aa:bb:cc:dd:ee:ff',hostname='printer-east.example.test',dhcp_lease_id='lease-x' WHERE id='498'`); err != nil {
		t.Fatal(err)
	}
	seedSpaceAndSubnet(t, db, "west", "west-sn", "10.100.0.0/23")
	seedAddress(t, db, "west-id", "west", "west-sn", "10.100.1.242", address.StatusStatic)
	seedSpaceAndSubnet(t, db, "east", "v6", "2001:db8::/64")
	seedAddress(t, db, "v6", "east", "v6", "2001:db8::4", address.StatusStatic)
	m := address.NewManager(db)
	for q, n := range map[string]int{"10.100.0.1": 1, "10.100.1.45": 1, "10.100.1.242": 2, "10.100.1.254": 1, "AA-BB-CC-DD-EE-FF": 1, "PRINTER-EAST.EXAMPLE.TEST.": 1, "lease-x": 1, "2001:0DB8:0:0::4": 1, "_": 0, "%": 0} {
		got, count, err := m.ListAddresses(address.AddressFilter{Search: q, PageSize: 8})
		if err != nil || len(got) != n || int(count) != n {
			t.Fatalf("%s count=%d rows=%d err=%v", q, count, len(got), err)
		}
		for _, a := range got {
			if a.SpaceName == "" || a.SubnetCIDR == "" {
				t.Fatal(a)
			}
		}
	}
	view, err := NewLinkage(db).ViewAddress("east", "10.100.1.242")
	if err != nil || !view.SharedIP {
		t.Fatalf("view=%+v err=%v", view, err)
	}
}
