package configdraft

import (
	"encoding/json"
	"github.com/jincaiw/GoDDI/internal/config"
	"github.com/jincaiw/GoDDI/internal/dataplane"
	"path/filepath"
	"testing"
)

func TestScopeImpactUsesOnlyThisScopeAndSpace(t *testing.T) {
	s := newDraftService(t)
	store, err := dataplane.Open(config.DataPlaneLease, filepath.Join(t.TempDir(), "live.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := s.db.Exec(`INSERT INTO ipam_spaces(id,name) VALUES('east','east'),('west','west');
 INSERT INTO ipam_subnets(id,space_id,name,cidr,kind) VALUES('east-1','east','one','192.0.2.0/24','SUBNET');
 INSERT INTO dhcp_scopes(id,name,subnet,start_ip,end_ip) VALUES ('A','A','192.0.2.0/24','192.0.2.10','192.0.2.99')`); err != nil {
		t.Fatal(err)
	}
	d, err := s.Create("dhcp_scope", "A", 0, json.RawMessage(`{"subnet":"192.0.2.0/24","start_ip":"192.0.2.12","end_ip":"192.0.2.95","enabled":true}`), "operator")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ScopeImpactFor(t.Context(), nil, d); err == nil {
		t.Fatal("missing evidence accepted")
	}
	if _, err := store.DB.Exec(`INSERT INTO dhcp_leases(id,scope_id,ip_address,mac_address,lease_start,lease_end,status,last_seen)
 VALUES ('B','B','192.0.2.15','02:00:00:00:00:01',datetime('now'),datetime('now','+2 hours'),'active',datetime('now')),
 ('old','A','192.0.2.18','02:00:00:00:00:03',datetime('now'),datetime('now','-1 hour'),'active',datetime('now'));
 INSERT INTO resource_hold(hold_id,space_id,family,lo,hi,binding_id,revision) VALUES ('other','west',4,x'c000020a',x'c0000210','b',1)`); err != nil {
		t.Fatal(err)
	}
	if report, err := s.ScopeImpactFor(t.Context(), store.DB, d); err != nil || report.Blocked || report.Active != 0 || report.Held != 0 {
		t.Fatalf("unrelated: %+v %v", report, err)
	}
	if _, err := store.DB.Exec(`INSERT INTO dhcp_leases(id,scope_id,ip_address,mac_address,lease_start,lease_end,status,last_seen)
 VALUES('live','A','192.0.2.10','02:00:00:00:00:02',datetime('now'),datetime('now','+2 hours'),'active',datetime('now'));
 INSERT INTO resource_hold(hold_id,space_id,family,lo,hi,binding_id,revision) VALUES('own','east',4,x'c0000209',x'c000020b','live',1)`); err != nil {
		t.Fatal(err)
	}
	report, err := s.ScopeImpactFor(t.Context(), store.DB, d)
	if err != nil || !report.Blocked || report.Active != 1 || report.Held != 1 || len(report.Objects) != 2 || report.Objects[0].ID != "live" || report.Objects[0].Reason != "removed" {
		t.Fatalf("affected: %+v %v", report, err)
	}
	if _, err := s.db.Exec(`INSERT INTO ipam_subnets(id,space_id,name,cidr,kind) VALUES('west-1','west','two','192.0.2.0/24','SUBNET')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ScopeImpactFor(t.Context(), store.DB, d); err == nil {
		t.Fatal("ambiguous mapping guessed")
	}
}
