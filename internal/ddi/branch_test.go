package ddi

import (
	"database/sql"
	"errors"
	"github.com/jincaiw/GoDDI/internal/config"
	"github.com/jincaiw/GoDDI/internal/database"
	"path/filepath"
	"testing"
)

func controlDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := database.New(config.DatabaseConfig{Driver: "sqlite", DSN: filepath.Join(t.TempDir(), "control.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.RunMigrations(filepath.Join("..", "..", "migrations")); err != nil {
		t.Fatal(err)
	}
	return db.DB
}

func TestBranchPlanIsReadOnlyAndRejectsStaleReview(t *testing.T) {
	db := controlDB(t)
	if _, err := db.Exec(`INSERT INTO ipam_sites(id,name) VALUES('east','east');
 INSERT INTO ipam_spaces(id,name,site_id) VALUES('s','test','east');
 INSERT INTO ipam_vlans(id,site_id,space_id,number,name) VALUES('v','east','s',3,'dev');
 INSERT INTO dhcp_scopes(id,name,subnet,start_ip,end_ip,enabled) VALUES('other','other','192.0.2.0/25','192.0.2.40','192.0.2.100',0);
 INSERT INTO dhcp_reservations(id,scope_id,ip_address,mac_address,enabled) VALUES('r','other','192.0.2.4','02:00:00:00:00:01',1)`); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	b := BranchInput{Name: "test", Space: "s", Site: "east", VLAN: 3, CIDR: "192.0.2.0/24", Gateway: "192.0.2.1", Exclusions: []string{"192.0.2.5-192.0.2.10"}, LeaseSeconds: 3600}
	p, err := PreviewBranch(ctx, db, b, "")
	if err != nil || p.Start != "192.0.2.11" || p.End != "192.0.2.254" || p.Zone != "2.0.192.in-addr.arpa" {
		t.Fatalf("plan=%+v err=%v", p, err)
	}
	if p2, err := PreviewBranch(ctx, db, b, p.Digest); err != nil || p2.Digest != p.Digest {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM ipam_subnets WHERE space_id='s'").Scan(&n); err != nil || n != 0 {
		t.Fatal("preview changed a subnet", n, err)
	}
	if _, err := db.Exec("UPDATE dhcp_reservations SET ip_address='192.0.2.22' WHERE id='r'"); err != nil {
		t.Fatal(err)
	}
	if _, err := PreviewBranch(ctx, db, b, p.Digest); !errors.Is(err, ErrStale) {
		t.Fatal(err)
	}
	b.CIDR = "192.0.2.0/26"
	b.Start, b.End = "192.0.2.1", "192.0.2.40"
	p, err = PreviewBranch(ctx, db, b, "")
	if err != nil || p.Reverse != "review" || p.Zone != "" || p.Pool != "review" || p.Start != "" {
		t.Fatalf("%+v %v", p, err)
	}
	b.VLAN = 4
	if _, err := PreviewBranch(ctx, db, b, ""); !errors.Is(err, ErrInvalidPlan) {
		t.Fatal(err)
	}
}
func TestFreeIntervalHandlesOverlapAndLargePrefixes(t *testing.T) {
	got, ok := largestRun(span{1, 16777214}, []span{{10, 1200}, {1, 100}, {101, 102}, {102, 500}})
	if !ok || got.lo != 1201 || got.hi != 16777214 {
		t.Fatalf("%+v %v", got, ok)
	}
	if _, ok := largestRun(span{1, 5}, []span{{1, 2}, {3, 5}}); ok {
		t.Fatal("invented an address")
	}
}
