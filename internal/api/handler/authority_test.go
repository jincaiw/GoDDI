package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/jincaiw/GoDDI/internal/configver"
	"github.com/jincaiw/GoDDI/internal/dns/zone"
	"github.com/jincaiw/GoDDI/internal/ipam"
	"github.com/jincaiw/GoDDI/internal/rbac"
)

func TestLiveRolesRestrictSearchDetailExportAndWritesTogether(t *testing.T) {
	db := newControlPlaneTestDB(t)
	defer db.Close()
	withDNSRecordServices(t, db)
	_, err := db.Exec(`INSERT INTO users(id,username,password_hash) VALUES('reader','read-team','unused');
 INSERT INTO groups(id,name) VALUES('org','ops');
 INSERT INTO user_groups(user_id,group_id) VALUES('reader','org');
 INSERT INTO roles(id,name) VALUES('team','East'),('operator','Ops'),('audit','Audit');
 INSERT INTO user_roles(user_id,role_id) VALUES('reader','operator'),('reader','audit');
 INSERT INTO group_roles(group_id,role_id) VALUES('org','team');
 INSERT OR IGNORE INTO permissions(id,resource,action) VALUES('rd','dns','read'),('wr','dns','write');
 INSERT INTO role_permissions SELECT 'operator',id,CURRENT_TIMESTAMP FROM permissions WHERE resource='dns' AND action='write';
 INSERT INTO role_permissions SELECT 'audit',id,CURRENT_TIMESTAMP FROM permissions WHERE resource='dns' AND action='read';
 INSERT INTO dns_zones(id,name,type,soa_mname,soa_rname,serial) VALUES('visible','public.test.','primary','ns.','admin.',1),('secret','east.test.','primary','ns.','admin.',1);
 INSERT INTO dns_records(id,zone_id,name,value,type,ttl) VALUES('secret-record','secret','srv.east.test.','192.0.2.3','A',300);
 INSERT INTO dns_zone_permissions(id,zone_id,principal_type,principal_id,can_view,can_modify) VALUES('acl','secret','group','team',1,1);`)
	if err != nil {
		t.Fatal(err)
	}
	mgr := rbac.NewRBACManager(db)
	h := &Handlers{db: db, rbacMgr: mgr}
	roles, err := mgr.Resolve(t.Context(), "reader", map[string]bool{"audit": true}, nil)
	if err != nil || !roles.Allows("dns", "read") || roles.Allows("dns", "write") || len(roles.Roles) != 1 {
		t.Fatal(roles, err)
	}
	inspect := func(visible bool) {
		t.Helper()
		rc := chi.NewRouteContext()
		rc.URLParams.Add("id", "secret")
		req := httptest.NewRequest(http.MethodGet, "/zones/secret", nil)
		req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rc))
		req = req.WithContext(rbac.WithRoleIDs(rbac.WithUserID(req.Context(), "reader"), []string{"team"}))
		h.CurrentAuthority(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			s := ZoneSubject(r)
			z := zone.NewZoneManager(db, nil)
			list, total, err := z.ListZones(zone.ZoneFilter{Viewer: s, Name: "east", PageSize: 1})
			if err != nil || (total == 1) != visible || (len(list) == 1) != visible {
				t.Fatal(list, total, err)
			}
			matrix, err := z.RightsFor(zone.Subject{User: "reviewer", Roles: []string{"team"}}, *s, "")
			if err != nil || len(matrix) != 2 || matrix[0].ID != "secret" || matrix[0].Read != visible || matrix[0].Write != visible || matrix[0].Delete || !matrix[1].Read {
				t.Fatal(matrix, err)
			}
			_, total, err = zone.NewRecordManager(db, nil, z).ListRecords(zone.RecordFilter{Viewer: s, Name: "srv"})
			if err != nil || (total == 1) != visible {
				t.Fatal(total, err)
			}
			for _, action := range []string{"view", "modify", "delete"} {
				if ZoneAccess(r, "secret", action) != (visible && action != "delete") {
					t.Fatal(action)
				}
			}
			if !visible {
				for idx, f := range []http.HandlerFunc{GetDNSZone, ExportZoneFile, UpdateDNSZone} {
					check := "view"
					if idx == 2 {
						check = "modify"
					}
					rec := httptest.NewRecorder()
					RequireZonePermission(check)(f).ServeHTTP(rec, r)
					if rec.Code != http.StatusForbidden {
						t.Fatalf("zone ACL returned %d", rec.Code)
					}
				}
			}
		})).ServeHTTP(httptest.NewRecorder(), req)
	}
	// Keep stale JWT role ids across requests and revoke the actual group.
	inspect(true)
	if _, err = db.Exec("DELETE FROM user_groups WHERE user_id='reader'"); err != nil {
		t.Fatal(err)
	}
	inspect(false)
}

func TestRevisionVisibilityAndScopedRetryUseLiveZoneACL(t *testing.T) {
	db := newControlPlaneTestDB(t)
	defer db.Close()
	_, err := db.Exec(`INSERT INTO dns_zones(id,name,type,soa_mname,soa_rname,serial) VALUES('open','open.test.','primary','ns.','admin.',1),('private','private.test.','primary','ns.','admin.',1);
 INSERT INTO dns_zone_permissions(id,zone_id,principal_type,principal_id,can_view,can_modify) VALUES('acl','private','user','reader',1,0);
 INSERT INTO config_revisions(id,resource_type,resource_id,revision,status,content,content_hash)
 VALUES ('a','dns_zone','open',1,'failed','{}','h'),('b','dns_records','private',1,'failed','{}','h'),('c','dhcp_scope','pool',1,'failed','{}','h');
 INSERT INTO config_release_outbox(revision_id,resource_type,resource_id,revision,status)
 SELECT id,resource_type,resource_id,revision,'failed' FROM config_revisions;`)
	if err != nil {
		t.Fatal(err)
	}
	svc := configver.NewService(db)
	for _, c := range []struct {
		v     configver.Visibility
		total int
	}{
		{configver.Visibility{NoDNS: true}, 1},
		{configver.Visibility{Viewer: &zone.Subject{User: "unknown"}}, 2},
		{configver.Visibility{Viewer: &zone.Subject{User: "reader"}}, 3},
	} {
		revs, total, err := svc.List(configver.ListFilter{Visibility: c.v, PageSize: 1})
		if err != nil || len(revs) != 1 || total != int64(c.total) {
			t.Fatal(total, err)
		}
		receipts, err := svc.ListVisibleReleases("failed", 10, c.v)
		if err != nil || len(receipts) != c.total {
			t.Fatal(receipts, err)
		}
	}
	n, err := svc.RetryVisible("", "", configver.Visibility{Viewer: &zone.Subject{User: "reader"}})
	if err != nil || n != 2 {
		t.Fatal(n, err)
	}
	failed, err := svc.ListReleases("failed", 10)
	if err != nil || len(failed) != 1 || failed[0].ResourceID != "private" {
		t.Fatal(failed, err)
	}
	rev, err := svc.Get("b")
	if err != nil || rev.Status != configver.StatusFailed {
		t.Fatal(rev, err)
	}
}

func TestAddressEvidenceRespectsLiveZoneAndModuleAccess(t *testing.T) {
	db := newControlPlaneTestDB(t)
	seedControlSubnet(t, db, "east", "office", "192.0.2.0/24")
	link := ipam.NewLinkage(db)
	withIPAMServices(t, &IPAMServiceContainer{DB: db, Linkage: link, AddressMgr: link.Addresses()})
	withDNSRecordServices(t, db)
	mustExec := func(sql string) {
		t.Helper()
		if _, err := db.Exec(sql); err != nil {
			t.Fatal(err)
		}
	}
	mustExec(`
 INSERT INTO users(id,username,password_hash) VALUES('operator','operator-test','unused'),('planner','planner-test','unused');
 INSERT INTO roles(id,name) VALUES('planning','Planning'),('sources','Evidence');
 INSERT INTO user_roles(user_id,role_id) VALUES('operator','planning'),('operator','sources'),('planner','planning'),('planner','sources');
 INSERT OR IGNORE INTO permissions(id,resource,action) VALUES('rp','ipam','read'),('rd','dns','read'),('rl','dhcp','read');
 INSERT INTO role_permissions SELECT 'planning',id,CURRENT_TIMESTAMP FROM permissions WHERE action='read' AND resource='ipam';
 INSERT INTO role_permissions SELECT 'sources',id,CURRENT_TIMESTAMP FROM permissions WHERE action='read' AND resource IN ('dns','dhcp');
 INSERT INTO ipam_addresses(id,subnet_id,space_id,ip_address,status,observed_state) VALUES('printer','office','east','192.0.2.8','used','unknown');
 INSERT INTO dhcp_scopes(id,name,subnet,start_ip,end_ip,router,enabled)
 VALUES('pool','Office DHCP','192.0.2.0/24','192.0.2.2','192.0.2.40','192.0.2.1',1);
 INSERT INTO dhcp_ipam_observation_events(event_id,version,entity,action,generation,sequence,source,occurred_at,payload_version,payload,status)
 VALUES('seen',1,'dhcp_lease','bind',1,1,'dhcp','2025-07-01T00:00:00Z',1,
 '{"action":"bind","scope_id":"pool","space_id":"east","ip":"192.0.2.8","hostname":"printer"}','done');
 INSERT INTO dns_zones(id,name,type,soa_mname,soa_rname,serial)
 VALUES('shared','shared.test.','primary','ns.','admin.',1),('restricted','restricted.test.','primary','ns.','admin.',1);
 INSERT INTO dns_zone_permissions(id,zone_id,principal_type,principal_id,can_view)
 VALUES('private','restricted','user','operator',1);
 INSERT INTO dns_records(id,zone_id,name,value,type,ttl)
 SELECT id,id,'printer.'||name,'192.0.2.8','A',300 FROM dns_zones WHERE id IN ('shared','restricted');
 INSERT INTO dns_zone_changes(id,zone_id,serial,change_type,name,type,value,created_at)
 SELECT id,zone_id,1,'add',name,type,value,'2025-07-01 00:00:00' FROM dns_records WHERE id IN ('shared','restricted');`)

	mgr := rbac.NewRBACManager(db)
	h := &Handlers{db: db, rbacMgr: mgr}
	router := chi.NewRouter()
	router.Use(h.CurrentAuthority, rbac.RequirePermission(mgr, "ipam", "read"))
	view := WithIPAMAddressViewPermissions(mgr)
	router.With(view).Get("/view", GetIPAMAddressView)
	router.With(rbac.RequirePermission(mgr, "dhcp", "read"), view).Get("/history", IPAMAddressEvents)
	get := func(user, path string, status int, dest any) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path+"?space_id=east&ip=192.0.2.8&at=2025-07-02T00:00:00Z", nil)
		// Stale session roles must never restore membership revoked in the database.
		ctx := rbac.WithRoleIDs(rbac.WithUserID(req.Context(), user), []string{"planning", "sources"})
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req.WithContext(ctx))
		if rec.Code != status || user == "planner" && strings.Contains(rec.Body.String(), "restricted") {
			t.Fatalf("%s %s returned %d %s", user, path, rec.Code, rec.Body)
		}
		if dest != nil {
			if err := json.Unmarshal(rec.Body.Bytes(), dest); err != nil {
				t.Fatal(err)
			}
		}
	}
	for user, want := range map[string]int{"operator": 2, "planner": 1} {
		var detail struct{ Data ipam.AddressView }
		get(user, "/view", http.StatusOK, &detail)
		d := detail.Data
		if !d.Access.DNS || !d.Access.DHCP || d.Access.DNSPartial != (want == 1) || len(d.DNSRecords) != want || len(d.DHCPScopes) != 1 {
			t.Fatalf("%s detail = %+v", user, d)
		}
		var history struct {
			Data struct {
				Publications []ipam.PublicationChange
				Events       []ipam.AddressEvent
			}
		}
		get(user, "/history", http.StatusOK, &history)
		if len(history.Data.Publications) != want || len(history.Data.Events) != 1 || history.Data.Events[0].Hostname != "printer" {
			t.Fatalf("%s history = %+v", user, history)
		}
	}
	mustExec("DELETE FROM user_roles WHERE user_id='planner' AND role_id='sources'")
	var restricted struct{ Data ipam.AddressView }
	get("planner", "/view", http.StatusOK, &restricted)
	d := restricted.Data
	if d.Address == nil || d.Access != (ipam.AddressViewAccess{}) || len(d.DNSRecords)+len(d.DHCPScopes)+len(d.Conflicts) != 0 {
		t.Fatalf("IPAM-only view = %+v", d)
	}
	get("planner", "/history", http.StatusForbidden, nil)
	mustExec("DELETE FROM user_roles WHERE user_id='planner' AND role_id='planning'")
	get("planner", "/view", http.StatusForbidden, nil)
	get("planner", "/history", http.StatusForbidden, nil)
}
