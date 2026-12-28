package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/jincaiw/GoDDI/internal/configver"
	"github.com/jincaiw/GoDDI/internal/dns/zone"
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
