package ddi

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/jincaiw/GoDDI/internal/config"
	"github.com/jincaiw/GoDDI/internal/dataplane"
)

func TestIPv6PlanningUsesClaimsWithoutEnumerating(t *testing.T) {
	db := controlDB(t)
	d, err := dataplane.Open(config.DataPlaneLease, filepath.Join(t.TempDir(), "lease.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	_, err = db.Exec(`INSERT INTO ipam_spaces(id,name) VALUES('east','East'),('west','West');
 INSERT INTO ipam_subnets(id,space_id,name,cidr,kind) VALUES('lan','east','wired','2001:db8:1::/64','SUBNET'),
 ('campus','east','campus','2001:db8:1::/48','CONTAINER'), ('other','west','remote','2001:db8:2::/48','SUBNET');
 INSERT INTO ipam_addresses(id,subnet_id,ip_address,status) VALUES('a','lan','2001:db8:1::1','static'),('b','lan','2001:db8:1::2','available');
 INSERT INTO dhcp_scopes(id,name,subnet,start_ip,end_ip) VALUES('s','lab','2001:db8:1::/48','2001:db8:1::1','2001:db8:1::2');
 INSERT INTO dhcp_v6_pools(id,scope_id,start_ip,end_ip,kind,delegated_prefix_length) VALUES('pd','s','2001:db8:1:100::','2001:db8:1:200::','prefix_delegation',56)`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = d.DB.Exec(`INSERT INTO dhcp_v6_bindings(id,scope_id,address,prefix_len,duid,iaid,ia_kind,lease_start,valid_end,preferred_end,status)
 VALUES('b','s','2001:db8:1:3ff::1',128,'000111FF',4294967295,'na',datetime('now'),datetime('now','+1 hour'),datetime('now','+30 minutes'),'active')`); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		access, live       bool
		basis, free, first string
	}{
		{false, true, "ipam", "255", "2001:db8:1:100::/56"},
		{true, false, "configured", "253", "2001:db8:1:300::/56"},
		{true, true, "observed", "252", "2001:db8:1:400::/56"},
	} {
		store := d.DB
		if !c.live {
			store = nil
		}
		p, err := PrefixPlan(t.Context(), db, store, "east", "campus", 56, c.access)
		if err != nil || len(p.Spaces) != 2 || len(p.Prefixes) != 2 || p.Prefixes[1].ParentID != "campus" || p.Prefixes[1].Depth != 1 || p.Total != "256" || p.Available != c.free || p.Basis != c.basis || len(p.Candidates) != 8 || p.Candidates[0] != c.first {
			t.Fatal(p, err)
		}
	}
	auto, err := PrefixPlan(t.Context(), db, nil, "", "", 56, false)
	if err != nil || auto.SpaceID != "east" || auto.Selected != "campus" || auto.Available != "255" {
		t.Fatal(auto, err)
	}
	if _, err = db.Exec("INSERT INTO ipam_addresses(id,subnet_id,ip_address,status) VALUES('auto','campus','2001:db8:1:1ff::3','used')"); err != nil {
		t.Fatal(err)
	}
	auto, err = PrefixPlan(t.Context(), db, nil, "", "", 56, false)
	if err != nil || auto.Available != "254" {
		t.Fatal("implicit space lost occupancy", auto, err)
	}
	p, err := PrefixPlan(t.Context(), db, d.DB, "east", "lan", 128, true)
	if err != nil || p.Total != "18446744073709551616" || p.Available != "18446744073709551615" || p.Candidates[1] != "2001:db8:1::2/128" {
		t.Fatal(p, err)
	}
	if _, err = PrefixPlan(t.Context(), db, nil, "west", "lan", 80, false); !errors.Is(err, ErrInput) {
		t.Fatal(err)
	}
	if _, err = PrefixPlan(t.Context(), db, nil, "east", "lan", 63, false); !errors.Is(err, ErrInput) {
		t.Fatal(err)
	}
	if _, err = db.Exec("UPDATE ipam_subnets SET cidr='2001:db8:1::/56' WHERE id='other'"); err != nil {
		t.Fatal(err)
	}
	p, err = PrefixPlan(t.Context(), db, d.DB, "east", "campus", 64, true)
	if err != nil || p.Blocked != "spaces" || len(p.Candidates) != 0 || p.Available != "" {
		t.Fatal(p, err)
	}
}

func TestIPv6BindingFiltersAndHistory(t *testing.T) {
	d, err := dataplane.Open(config.DataPlaneLease, filepath.Join(t.TempDir(), "lease.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err = d.DB.Exec(`INSERT INTO dhcp_v6_bindings(id,scope_id,pool_id,address,prefix_len,duid,iaid,ia_kind,lease_start,valid_end,preferred_end,status)
 VALUES('na','s','east','2001:db8:1:3ff::1',128,'000111FF',4294967295,'na',datetime('now'),datetime('now','+1 hour'),datetime('now','+30 minutes'),'active'),
 ('pd','s','pd','2001:db8:1:100::',56,'000111FF',4294967295,'pd',datetime('now'),datetime('now','+1 hour'),datetime('now','+30 minutes'),'active'),
 ('old','s','','2001:db8:1:200::',56,'000111FF',4294967295,'pd',datetime('now','-2 hours'),datetime('now','-1 hour'),datetime('now','-90 minutes'),'active')`); err != nil {
		t.Fatal(err)
	}
	filter := BindingFilter{DUID: "00:01:11:ff", IAID: "4294967295", Page: 1}
	got, err := IPv6History(t.Context(), d.DB, "lab", filter)
	if err != nil || got.Total != 3 || len(got.Items) != 3 || got.Addresses != 1 || got.Prefixes != 1 {
		t.Fatal(got, err)
	}
	filter.Resource = "2001:0db8:1:0100::/56"
	got, err = IPv6History(t.Context(), d.DB, "lab", filter)
	if err != nil || got.Total != 1 || got.Items[0].Resource != "2001:db8:1:100::/56" || got.Items[0].IAID != 4294967295 {
		t.Fatal(got, err)
	}
	filter.Resource = "2001:db8:1:200::/56"
	got, err = IPv6History(t.Context(), d.DB, "lab", filter)
	if err != nil || got.Total != 1 || got.Items[0].Status != "expired" || got.Prefixes != 0 {
		t.Fatal(got, err)
	}
	for _, invalid := range []BindingFilter{{Page: 1, DUID: "not-hex"}, {Page: 1, IAID: "4294967296"}, {Page: 1, Resource: "::ffff:192.0.2.1"}, {Page: 1, Resource: "2001:db8::1/56"}, {Page: 0}} {
		if _, err = IPv6History(t.Context(), d.DB, "lab", invalid); !errors.Is(err, ErrInput) {
			t.Fatal(invalid, err)
		}
	}
}
