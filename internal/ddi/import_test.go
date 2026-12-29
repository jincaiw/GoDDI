package ddi

import (
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/jincaiw/GoDDI/internal/config"
	"github.com/jincaiw/GoDDI/internal/dataplane"
	"github.com/jincaiw/GoDDI/internal/dns/zone"
)

func importer(t *testing.T) *Migrator {
	t.Helper()
	db := controlDB(t)
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`INSERT INTO ipam_spaces(id,name) VALUES('a','East'),('b','West');
 INSERT INTO ipam_subnets(id,name,space_id,cidr) VALUES('n1','Lan','a','192.0.2.0/24'),('n2','Lab','b','192.0.2.0/24'),('n3','Pool','a','198.51.100.0/24');
 INSERT INTO dhcp_scopes(id,name,subnet,start_ip,end_ip) VALUES('s','Lab','198.51.100.0/24','198.51.100.10','198.51.100.90');
 INSERT INTO dns_zones(id,name,type,soa_mname,soa_rname,serial) VALUES('z','lab.example.','primary','ns.lab.example.','hostmaster.lab.example.',1);`); err != nil {
		t.Fatal(err)
	}
	return &Migrator{DB: db, DNS: zone.NewRecordManager(db, nil, nil), User: "user"}
}
func importCount(t *testing.T, m *Migrator, table string, want int) {
	t.Helper()
	var count int
	if err := m.DB.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&count); err != nil || count != want {
		t.Fatalf("table %s=%d, want %d: %v", table, count, want, err)
	}
}

func TestMappedImportIsAtomicScopedAndIdempotent(t *testing.T) {
	m := importer(t)
	in := ImportInput{Action: "columns", CSV: "\ufeffTeam,CIDR,Endpoint,Who\r\na,n1,192.0.2.4,Zoë\r\nb,n2,192.0.2.4,孙\r\n"}
	ctx := t.Context()
	col, err := m.Run(ctx, "addresses", in)
	if err != nil || col.Columns[0] != "Team" {
		t.Fatal(col, err)
	}
	in.Action = "review"
	in.Mapping = map[string]string{"space_id": "Team", "subnet_id": "CIDR", "ip_address": "Endpoint", "owner": "Who"}
	plan, err := m.Run(ctx, "addresses", in)
	if err != nil || plan.Created != 2 || plan.Applied {
		t.Fatal(plan, err)
	}
	importCount(t, m, "ipam_addresses", 0)
	in.Action = "commit"
	in.Digest = plan.Digest
	tampered := in
	tampered.CSV = strings.ReplaceAll(in.CSV, "Zoë", "Different")
	if _, err = m.Run(ctx, "addresses", tampered); !errors.Is(err, ErrStale) {
		t.Fatal(err)
	}
	importCount(t, m, "ipam_addresses", 0)
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			out, err := m.Run(ctx, "addresses", in)
			if err != nil || !out.Applied || out.Receipt == nil || len(out.Receipt.Steps) != 2 {
				t.Errorf("commit=%+v err=%v", out, err)
			}
		})
	}
	wg.Wait()
	importCount(t, m, "ipam_addresses", 2)
	importCount(t, m, "ddi_import_batches", 1)
	in.Action = "review"
	same, err := m.Run(ctx, "addresses", in)
	if err != nil || same.Unchanged != 2 || same.Created != 0 {
		t.Fatal(same, err)
	}
	in.CSV += "b,n2,192.0.2.6,Lee\na,n2,=formula,Oops\nwrong,width\n"
	invalid, err := m.Run(ctx, "addresses", in)
	if err != nil || invalid.Conflicts != 2 || invalid.Rows[3].Line != 5 || !strings.Contains(invalid.ErrorsCSV, "'=formula") {
		t.Fatal(invalid, err)
	}
	importCount(t, m, "ipam_addresses", 2)
	in.Action = "commit"
	in.Digest = invalid.Digest
	if _, err = m.Run(ctx, "addresses", in); !errors.Is(err, ErrStale) {
		t.Fatal(err)
	}
	importCount(t, m, "ipam_addresses", 2)
	history, err := m.Run(ctx, "addresses", ImportInput{Action: "history"})
	if err != nil || len(history.History) != 1 || history.History[0].Steps[0].Undo != "release" {
		t.Fatal(history, err)
	}
}

func TestReservationBatchChecksLiveOwnerAndStalePlan(t *testing.T) {
	m := importer(t)
	in := ImportInput{Action: "review", Defaults: map[string]string{"space_id": "a", "scope_id": "s"}, Mapping: map[string]string{"ip_address": "IP", "mac_address": "Client"}, CSV: "IP,Client\n198.51.100.11,02:00:00:00:00:01\n"}
	ctx := t.Context()
	if _, err := m.Run(ctx, "reservations", in); !errors.Is(err, ErrOwner) {
		t.Fatal(err)
	}
	d, err := dataplane.Open(config.DataPlaneLease, filepath.Join(t.TempDir(), "lease.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	m.Live = d.DB
	assertBlocked := func() {
		t.Helper()
		p, err := m.Run(ctx, "reservations", in)
		if err != nil || p.Conflicts != 1 || p.Created != 0 {
			t.Fatalf("missing, disabled or divergent live scope: report=%+v err=%v", p, err)
		}
	}
	assertBlocked()
	if _, err = m.Live.Exec(`INSERT INTO dhcp_scopes(id,name,subnet,start_ip,end_ip,enabled) VALUES('s','Lab','198.51.100.0/24','198.51.100.10','198.51.100.90',0)`); err != nil {
		t.Fatal(err)
	}
	assertBlocked()
	if _, err = m.Live.Exec(`UPDATE dhcp_scopes SET enabled=1,end_ip='198.51.100.89'`); err != nil {
		t.Fatal(err)
	}
	assertBlocked()
	if _, err = m.Live.Exec(`UPDATE dhcp_scopes SET end_ip='198.51.100.90'`); err != nil {
		t.Fatal(err)
	}
	if _, err = m.DB.Exec("UPDATE dhcp_scopes SET enabled=0"); err != nil {
		t.Fatal(err)
	}
	assertBlocked()
	if _, err = m.DB.Exec("UPDATE dhcp_scopes SET enabled=1"); err != nil {
		t.Fatal(err)
	}
	dup := in
	dup.CSV += "198.51.100.12,02-00-00-00-00-01\n"
	p, err := m.Run(ctx, "reservations", dup)
	if err != nil || p.Conflicts != 1 || p.Rows[1].Issue != "duplicate" {
		t.Fatal(p, err)
	}
	in.Defaults["space_id"] = "b"
	p, err = m.Run(ctx, "reservations", in)
	if err != nil || p.Conflicts != 1 || p.Rows[0].Issue != "ambiguous" {
		t.Fatal(p, err)
	}
	in.Defaults["space_id"] = "a"
	p, err = m.Run(ctx, "reservations", in)
	if err != nil || p.Created != 1 {
		t.Fatal(p, err)
	}
	if _, err = m.Live.Exec(`INSERT INTO dhcp_leases(id,scope_id,ip_address,mac_address,lease_start,lease_end,status,last_seen) VALUES('lease','s','198.51.100.11','02:00:00:00:00:02',datetime('now'),datetime('now','+1 hour'),'active',datetime('now'))`); err != nil {
		t.Fatal(err)
	}
	in.Action = "commit"
	in.Digest = p.Digest
	if _, err = m.Run(ctx, "reservations", in); !errors.Is(err, ErrStale) {
		t.Fatal(err)
	}
	importCount(t, m, "dhcp_reservations", 0)
	if _, err = m.Live.Exec("UPDATE dhcp_leases SET lease_end=datetime('now','-1 hour')||' +0000 UTC'"); err != nil {
		t.Fatal(err)
	}
	res, err := m.Run(ctx, "reservations", in)
	if err != nil || !res.Applied {
		t.Fatal(res, err)
	}
	importCount(t, m, "dhcp_reservations", 1)
}

func TestRecordBatchRechecksACLAndSerial(t *testing.T) {
	m := importer(t)
	ctx := t.Context()
	in := ImportInput{Action: "review", Defaults: map[string]string{"zone_id": "z"}, Mapping: map[string]string{"type": "T", "name": "N", "value": "Data"}, CSV: "N,T,Data\nwww,A,192.0.2.4\n@,AAAA,2001:db8::1\n"}
	p, err := m.Run(ctx, "records", in)
	if err != nil || p.Created != 2 {
		t.Fatal(p, err)
	}
	importCount(t, m, "dns_records", 0)
	in.Action = "commit"
	in.Digest = p.Digest
	if _, err = m.DB.Exec("INSERT INTO dns_zone_permissions(id,zone_id,principal_type,principal_id,can_view,can_modify) VALUES('acl','z','group','ops',1,1)"); err != nil {
		t.Fatal(err)
	}
	if _, err = m.Run(ctx, "records", in); !errors.Is(err, ErrStale) {
		t.Fatal(err)
	}
	importCount(t, m, "dns_records", 0)
	m.Roles = []string{"ops"}
	out, err := m.Run(ctx, "records", in)
	if err != nil || out.Receipt == nil || out.Receipt.Created != 2 {
		t.Fatal(out, err)
	}
	importCount(t, m, "dns_records", 2)
	var serial int
	if err = m.DB.QueryRow("SELECT serial FROM dns_zones WHERE id='z'").Scan(&serial); err != nil || serial == 1 {
		t.Fatal(serial, err)
	}
	in.Action = "review"
	in.CSV += "www,CNAME,other.example.\n"
	review, err := m.Run(ctx, "records", in)
	if err != nil || review.Unchanged != 2 || review.Conflicts != 1 {
		t.Fatal(review, err)
	}
	m.Roles = nil
	hist, err := m.Run(ctx, "records", ImportInput{Action: "history"})
	if err != nil || len(hist.History) != 0 {
		t.Fatal(hist, err)
	}
}

func TestMappedImportClaimsOnlyUnmodifiedEmptySlots(t *testing.T) {
	m := importer(t)
	ctx := t.Context()
	if _, err := m.DB.Exec(`INSERT INTO ipam_addresses(id,subnet_id,space_id,ip_address,status) VALUES('slot','n1','a','192.0.2.31','available')`); err != nil {
		t.Fatal(err)
	}
	in := ImportInput{Action: "review", Defaults: map[string]string{"space_id": "a", "subnet_id": "n1"}, Mapping: map[string]string{"ip_address": "IP", "hostname": "Name"}, CSV: "IP,Name\n192.0.2.31,printer-33\n"}
	preview, err := m.Run(ctx, "addresses", in)
	if err != nil || preview.Created != 1 || preview.Conflicts != 0 {
		t.Fatal(preview, err)
	}
	check := func(status, name string) {
		t.Helper()
		var actual, host string
		if err := m.DB.QueryRow("SELECT status,coalesce(hostname,'') FROM ipam_addresses WHERE id='slot'").Scan(&actual, &host); err != nil || actual != status || host != name {
			t.Fatal(actual, host, err)
		}
	}
	check("available", "")
	for _, change := range []string{"owner='ops'", "observed_state='up'", "mac_address='02:00:00:00:00:01'", "dhcp_lease_id='lease'", "last_seen=datetime('now')", "description='keep'"} {
		if _, err = m.DB.Exec("UPDATE ipam_addresses SET " + change + " WHERE id='slot'"); err != nil {
			t.Fatal(change, err)
		}
		review, err := m.Run(ctx, "addresses", in)
		if err != nil || review.Conflicts != 1 || review.Created != 0 {
			t.Fatal(change, review, err)
		}
		stale := in
		stale.Action, stale.Digest = "commit", preview.Digest
		if _, err = m.Run(ctx, "addresses", stale); !errors.Is(err, ErrStale) {
			t.Fatal("modified placeholder accepted", change, err)
		}
		check("available", "")
		if _, err = m.DB.Exec("UPDATE ipam_addresses SET owner=null,observed_state='unknown',mac_address=null,dhcp_lease_id=null,last_seen=null,description=null WHERE id='slot'"); err != nil {
			t.Fatal(err)
		}
	}
	in.Action, in.Digest = "commit", preview.Digest
	got, err := m.Run(ctx, "addresses", in)
	if err != nil || !got.Applied || got.Receipt.Steps[0].Resource != "slot" {
		t.Fatal(got, err)
	}
	check("used", "printer-33")
	importCount(t, m, "ipam_addresses", 1)
	importCount(t, m, "ipam_history", 1)
}
