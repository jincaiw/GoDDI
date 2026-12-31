package server

import (
	"github.com/jincaiw/GoDDI/internal/config"
	"github.com/jincaiw/GoDDI/internal/dns/zone"
	"github.com/miekg/dns"
	"testing"
)

func TestAuthoritativeViewsFollowZoneSnapshot(t *testing.T) {
	zs, db := newTestZoneStoreWithDB(t, string(zone.ZoneTypePrimary), nil)
	defer zs.Close()
	srv := New(&config.Config{}, nil, nil, nil, nil, nil, zs)
	update := func(stmt string) {
		t.Helper()
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
		zs.ReloadNow()
	}
	check := func(client string, allow bool) {
		t.Helper()
		answer, denied, found := srv.DebugLocalAuthoritative("WWW.Example.Test.", dns.TypeA, client)
		if allow {
			if denied || !found || answer == nil || len(answer.Answer) != 1 {
				t.Fatalf("expected local answer for %q: %v %v %v", client, answer, denied, found)
			}
		} else if !denied || found || answer != nil {
			t.Fatalf("must refuse without recursion for %q: %v %v %v", client, answer, denied, found)
		}
	}
	update(`INSERT INTO dns_records(id,zone_id,name,type,ttl,value) VALUES ('a','z1','www.example.test.','A',300,'192.0.2.66');
 INSERT INTO dns_views(id,name,source_cidrs) VALUES ('a','Office','["192.0.2.0/24"]');
 UPDATE dns_zones SET view_id='a'`)
	check("192.0.2.10", true)
	// Keep an in-flight request pinned to the publication that authorized it.
	pinned := zs.ForQuery("www.example.test.", "192.0.2.10")
	if pinned.Denied {
		t.Fatal("allowed query was refused")
	}
	check("198.51.100.20", false)
	update(`UPDATE dns_views SET source_cidrs='["2001:db8::/64"]';
 UPDATE dns_records SET value='192.0.2.67' WHERE id='a'`)
	if old := pinned.Lookup(dns.TypeA); len(old) != 1 || old[0].(*dns.A).A.String() != "192.0.2.66" {
		t.Fatalf("query crossed published versions: %v", old)
	}
	check("192.0.2.10", false)
	check("2001:db8::1", true)
	update(`UPDATE dns_views SET source_cidrs='broken'`)
	check("2001:db8::1", false)
	update(`DELETE FROM dns_views`)
	check("2001:db8::1", false)
	update(`UPDATE dns_zones SET view_id=NULL`)
	check("198.51.100.20", true)
	// A more specific matching source wins a priority tie. An explicit
	// higher priority can still override it.
	update(`INSERT INTO dns_views(id,name,source_cidrs,priority) VALUES
 ('wide','Wide','["192.0.0.0/8"]',1),('a','Office','["192.0.2.0/24"]',1);
 UPDATE dns_zones SET view_id='a'`)
	check("192.0.2.10", true)
	update(`UPDATE dns_views SET priority=3 WHERE id='wide'`)
	check("192.0.2.10", false)
}
