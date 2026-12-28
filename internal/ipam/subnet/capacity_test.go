package subnet

import (
	"testing"
)

func TestNetworkCapacitySeparatesSparsePrefixesAndCountsStatic(t *testing.T) {
	db := newTestDB(t)
	m := NewManager(db)
	for _, s := range []string{"east", "west"} {
		seedSpace(t, db, s)
	}
	makeSubnet := func(space, cidr string) string {
		s, err := m.CreateSubnet(space, "lab "+cidr, cidr, SubnetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return s.ID
	}
	id := makeSubnet("east", "203.0.113.0/29")
	if _, err := db.Exec(`UPDATE ipam_addresses SET status=CASE WHEN ip_address LIKE '%.4' THEN 'reserved' ELSE 'static' END WHERE subnet_id=? AND ip_address NOT IN ('203.0.113.5','203.0.113.6')`, id); err != nil {
		t.Fatal(err)
	}
	c, err := NetworkCapacity(t.Context(), db)
	if err != nil || c.Assigned != 3 || c.IPv4.Total != 6 || c.IPv4.Reserved != 1 || c.IPv4.Available != 2 {
		t.Fatalf("small subnet %+v: %v", c, err)
	}
	makeSubnet("west", "203.0.113.0/29")
	makeSubnet("west", "198.51.100.0/31")
	makeSubnet("east", "198.51.100.0/32")
	makeSubnet("west", "2001:db8::/64")
	retired := makeSubnet("east", "10.0.0.0/8")
	if _, err := db.Exec("UPDATE ipam_subnets SET lifecycle_state='retired' WHERE id=?", retired); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO ipam_subnets(id,space_id,name,cidr,kind) VALUES('container','east','parent','203.0.113.0/24','CONTAINER')"); err != nil {
		t.Fatal(err)
	}
	c, err = NetworkCapacity(t.Context(), db)
	if err != nil || c.Assigned != 3 || c.IPv4.Total != 15 || c.IPv4.Available != 11 || c.IPv6Total != "18446744073709551616" || c.IPv6Prefixes != 1 {
		t.Fatalf("mixed families %+v: %v", c, err)
	}
}
