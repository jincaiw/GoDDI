package subnet

import (
	"net"
	"strings"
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

// The allocation path and availability count include both RFC 3021 endpoints.
// Ensure the first endpoint is also visible in the address list.
func TestPointToPointAddressesMatchCapacity(t *testing.T) {
	db := newTestDB(t)
	seedSpace(t, db, "edges")
	m := NewManager(db)
	for _, tc := range []struct {
		cidr, first, last string
		count             int64
	}{
		{"192.0.2.0/31", "192.0.2.0", "192.0.2.1", 2},
		{"192.0.2.3/32", "192.0.2.3", "192.0.2.3", 1},
		{"192.0.2.4/30", "192.0.2.5", "192.0.2.6", 2},
		{"255.255.255.254/31", "255.255.255.254", "255.255.255.255", 2},
	} {
		s, err := m.CreateSubnet("edges", tc.cidr, tc.cidr, SubnetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		var n int64
		var first, last string
		if err = db.QueryRow(`SELECT COUNT(*), MIN(ip_address), MAX(ip_address) FROM ipam_addresses WHERE subnet_id=? AND status='available'`, s.ID).Scan(&n, &first, &last); err != nil {
			t.Fatal(err)
		}
		if n != tc.count || first != tc.first || last != tc.last {
			t.Errorf("%s: listed %d (%s to %s), want %d (%s to %s)", tc.cidr, n, first, last, tc.count, tc.first, tc.last)
		}
	}
}

func TestPrefillPreservesExistingAssignmentsAcrossBatches(t *testing.T) {
	db := newTestDB(t)
	seedSpace(t, db, "prefill")
	m := NewManager(db)
	s, err := m.CreateSubnet("prefill", "lab", "198.18.0.0/22", SubnetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var id string
	if err = db.QueryRow(`UPDATE ipam_addresses SET status='static', hostname='printer' WHERE subnet_id=? AND ip_address='198.18.2.1' RETURNING id`, s.ID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	_, network, err := net.ParseCIDR(s.CIDR)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err = autoCreateAddresses(tx, s.ID, s.SpaceID, network); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var total, assigned int
	if err = db.QueryRow(`SELECT COUNT(*), COUNT(CASE WHEN id=? AND status='static' AND hostname='printer' AND ip_address='198.18.2.1' THEN 1 END)
 FROM ipam_addresses WHERE subnet_id=?`, id, s.ID).Scan(&total, &assigned); err != nil {
		t.Fatal(err)
	}
	if total != 1022 || assigned != 1 {
		t.Fatalf("prefill created %d rows and preserved %d assignments", total, assigned)
	}
}

func BenchmarkCreateSubnetPrefill(b *testing.B) {
	for _, tc := range []struct {
		name, cidr string
		count      int
	}{
		{"IPv4_24", "198.18.0.0/24", 254},
		{"IPv4_20", "198.18.0.0/20", 4094},
		{"IPv4_16", "198.18.0.0/16", 65534},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				db := newTestDB(b)
				seedSpace(b, db, "bench")
				m := NewManager(db)
				b.StartTimer()
				s, err := m.CreateSubnet("bench", "bench", tc.cidr, SubnetOptions{})
				b.StopTimer()
				if err != nil {
					b.Fatal(err)
				}
				var count int
				if err = db.QueryRow(`SELECT COUNT(*) FROM ipam_addresses WHERE subnet_id=? AND status='available'`, s.ID).Scan(&count); err != nil {
					b.Fatal(err)
				}
				if count != tc.count {
					b.Fatalf("created %d addresses, want %d", count, tc.count)
				}
				if err = db.Close(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// Interrupt the second batch or the final metadata update. A subnet must not become visible with
// only the first batch or lose its old addresses if the replacement fails.
func TestPrefillFailureRollsBackSubnetAndAddresses(t *testing.T) {
	for _, name := range []string{"create", "resize", "metadata"} {
		t.Run(name, func(t *testing.T) {
			resize := name != "create"
			db := newTestDB(t)
			seedSpace(t, db, "atomic")
			m := NewManager(db)
			var id string
			if resize {
				old, err := m.CreateSubnet("atomic", "old", "192.0.2.0/29", SubnetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				id = old.ID
			}
			trigger := `CREATE TRIGGER reject_prefill BEFORE INSERT ON ipam_addresses WHEN NEW.ip_address='198.18.2.1'
                BEGIN SELECT RAISE(ABORT,'simulated address write failure'); END`
			if name == "metadata" {
				trigger = `CREATE TRIGGER reject_update BEFORE UPDATE OF cidr ON ipam_subnets
                BEGIN SELECT RAISE(ABORT,'simulated metadata write failure'); END`
			}
			if _, err := db.Exec(trigger); err != nil {
				t.Fatal(err)
			}
			var err error
			if resize {
				_, err = m.UpdateSubnet(id, SubnetOptions{Name: "replacement", CIDR: "198.18.0.0/22"})
			} else {
				_, err = m.CreateSubnet("atomic", "new", "198.18.0.0/22", SubnetOptions{})
			}
			if err == nil || !strings.Contains(err.Error(), "simulated") {
				t.Errorf("expected simulated failure, got %v", err)
			}
			var subnets, addresses int
			if err = db.QueryRow(`SELECT (SELECT COUNT(*) FROM ipam_subnets WHERE space_id='atomic'),(SELECT COUNT(*) FROM ipam_addresses WHERE space_id='atomic')`).Scan(&subnets, &addresses); err != nil {
				t.Fatal(err)
			}
			if !resize {
				if subnets != 0 || addresses != 0 {
					t.Fatalf("partial create left %d subnets, %d addresses", subnets, addresses)
				}
				return
			}
			row, err := m.GetSubnet(id)
			if err != nil {
				t.Fatal(err)
			}
			if subnets != 1 || addresses != 6 || row.CIDR != "192.0.2.0/29" || row.Name != "old" {
				t.Fatalf("failed resize left %d subnets, %d addresses, %s %s", subnets, addresses, row.CIDR, row.Name)
			}
			var oldRows int
			if err = db.QueryRow(`SELECT COUNT(*) FROM ipam_addresses WHERE subnet_id=? AND ip_address LIKE '192.0.2.%'`, id).Scan(&oldRows); err != nil || oldRows != 6 {
				t.Fatalf("retained %d old addresses: %v", oldRows, err)
			}
		})
	}
}

func TestConcurrentSubnetOverlapHasOneWinner(t *testing.T) {
	db := newTestDB(t)
	seedSpace(t, db, "shared")
	m := NewManager(db)
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, cidr := range []string{"192.0.2.0/24", "192.0.2.64/26"} {
		go func() {
			<-start
			_, err := m.CreateSubnet("shared", cidr, cidr, SubnetOptions{})
			results <- err
		}()
	}
	close(start)
	first, second := <-results, <-results
	if first == nil {
		first, second = second, first
	}
	if first == nil || !strings.Contains(first.Error(), "overlaps") || second != nil {
		t.Fatalf("want one overlap and one success, got %v and %v", first, second)
	}
	c, err := NetworkCapacity(t.Context(), db)
	if err != nil || c.IPv4.Total != c.IPv4.Available || (c.IPv4.Total != 254 && c.IPv4.Total != 62) {
		t.Fatalf("inconsistent capacity after concurrent creates: %+v (%v)", c, err)
	}
}
