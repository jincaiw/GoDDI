package ddi

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestInventoryReconcilesWithoutReassigning(t *testing.T) {
	m := importer(t)
	ctx := t.Context()
	if _, err := m.DB.Exec(`INSERT INTO ipam_sites(id,name) VALUES ('east','East campus'),('west','West campus');
 UPDATE ipam_spaces SET site_id='east' WHERE id='a';
 INSERT INTO ipam_vlans(id,name,site_id,space_id,number) VALUES('v','Office','east','a',100);
 UPDATE ipam_subnets SET vlan_id=100 WHERE id='n1';
 INSERT INTO ipam_addresses(id,space_id,subnet_id,ip_address,status,mac_address,owner) VALUES('p','a','n1','192.0.2.4','static','02:00:00:00:00:01','original')`); err != nil {
		t.Fatal(err)
	}
	read := func() InventoryItem {
		t.Helper()
		p, err := Inventory(ctx, m.DB, "a", "", "192.0.2.4")
		if err != nil || len(p.Rows) != 1 {
			t.Fatalf("inventory=%+v err=%v", p, err)
		}
		return p.Rows[0]
	}
	first := read()
	if first.Site != "East campus" || first.VLAN != 100 || first.VLANName != "Office" || first.State != "unknown" || first.Review != nil {
		t.Fatal(first)
	}
	in := ImportInput{Action: "review", Defaults: values{"site_id": "west", "space_id": "a", "subnet_id": "n1"}, Mapping: values{"name": "Asset", "source": "Provider", "mac_address": "MAC", "ip_address": "IP", "observed_at": "Observed"}, CSV: "Asset,Provider,MAC,IP,Observed\nprinter,CMDB,02:00:00:00:00:01,192.0.2.4," + time.Now().UTC().Add(-time.Hour).Format(time.RFC3339) + "\n"}
	p, err := m.Run(ctx, "assets", in)
	if err != nil || p.Conflicts != 1 {
		t.Fatal(p, err)
	}
	in.Defaults["site_id"] = "east"
	add := func() {
		t.Helper()
		in.Action = "review"
		p, err = m.Run(ctx, "assets", in)
		if err != nil || p.Created != 1 {
			t.Fatal(p, err)
		}
		in.Digest, in.Action = p.Digest, "commit"
		p, err = m.Run(ctx, "assets", in)
		if err != nil || !p.Applied {
			t.Fatal(p, err)
		}
	}
	add()
	in.Action = "review"
	repeated, err := m.Run(ctx, "assets", in)
	if err != nil || repeated.Unchanged != 1 {
		t.Fatal(repeated, err)
	}
	importCount(t, m, "ipam_assets", 1)
	importCount(t, m, "ipam_inventory_observations", 1)
	seen := read()
	if seen.State != "consistent" || seen.Sources[0].Source != "CMDB" {
		t.Fatal(seen)
	}
	review := ReviewInput{Space: "a", IP: seen.IP, Action: "ignore", Until: time.Now().Add(time.Hour).UnixMilli(), Evidence: seen.Evidence, Note: "Ticket"}
	mark, err := ReviewInventory(ctx, m.DB, "analyst", review)
	if err != nil || !read().Review.Current {
		t.Fatal(mark, err)
	}
	if _, err = ReviewInventory(ctx, m.DB, "analyst", review); !errors.Is(err, ErrStale) {
		t.Fatal("lost concurrent review", err)
	}
	if _, err = m.DB.Exec(`INSERT INTO dhcp_ipam_observation_events(event_id,version,entity,action,generation,sequence,source,occurred_at,payload_version,payload,status) VALUES
 ('e',1,'dhcp_lease','bind',1,1,'dhcp',datetime('now','-1 minute'),1,'{"space_id":"a","ip":"192.0.2.4","lease_id":"l1","action":"bind","mac":"02:00:00:00:00:02"}','done')`); err != nil {
		t.Fatal(err)
	}
	clash := read()
	if clash.Review.Current || clash.State != "conflict" || clash.DHCP.Reference != "l1" || clash.Planned != "static" || clash.Owner != "original" {
		t.Fatal(clash)
	}
	review.Previous = mark.ID
	if _, err = ReviewInventory(ctx, m.DB, "analyst", review); !errors.Is(err, ErrStale) {
		t.Fatal("stale evidence", err)
	}
	review.Action, review.Owner, review.Evidence, review.Until = "handoff", "field team", clash.Evidence, 0
	mark, err = ReviewInventory(ctx, m.DB, "analyst", review)
	if err != nil || read().Owner != "original" || read().Review.Owner != "field team" {
		t.Fatal(mark, err)
	}
	review.Action, review.Previous = "confirm", mark.ID
	if _, err = ReviewInventory(ctx, m.DB, "operator", review); err != nil || !read().Review.Current {
		t.Fatal(err)
	}
	clash = read()
	clash.classify(time.Now().Add(25 * time.Hour))
	if clash.State != "unknown" || clash.Review.Current || clash.Planned != "static" {
		t.Fatal("stale evidence cannot free a static address", clash)
	}
}
func TestInventorySparsePaginationAndNoStatusWithoutEvidence(t *testing.T) {
	m := importer(t)
	ctx := t.Context()
	for i := 1; i <= 57; i++ {
		if _, err := m.DB.Exec(`INSERT INTO ipam_addresses(id,space_id,subnet_id,ip_address,status,mac_address) VALUES(?,'a','n1',?,'used','02:00:00:00:00:01')`, fmt.Sprint(i), fmt.Sprintf("192.0.2.%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	one, err := Inventory(ctx, m.DB, "a", "", "")
	if err != nil || len(one.Rows) != inventoryPage || one.Next == "" {
		t.Fatal(err, one)
	}
	two, err := Inventory(ctx, m.DB, "a", one.Next, "")
	if err != nil || len(two.Rows) != 7 || two.Next != "" {
		t.Fatal(err, two)
	}
	i := one.Rows[0]
	i.DHCP = &Observation{At: time.Now().UnixMilli(), Action: "bind"}
	i.classify(time.Now())
	if i.State != "observed" {
		t.Fatal("absence of a MAC does not establish a match", i)
	}
}
