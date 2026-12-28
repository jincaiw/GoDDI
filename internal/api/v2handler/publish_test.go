package v2handler_test

import (
	"bytes"
	"encoding/json"
	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/config"
	"github.com/jincaiw/GoDDI/internal/dataplane"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/jincaiw/GoDDI/internal/api/v2handler"
	"github.com/jincaiw/GoDDI/internal/configdraft"
	"github.com/jincaiw/GoDDI/internal/configver"
)

// A publish that satisfies every check returns 202 with a pending job whose
// commit state is unknown: the revision was recorded, not applied.
func TestPublishReturns202PendingJob(t *testing.T) {
	db := newControlServices(t)
	live, err := dataplane.Open(config.DataPlaneLease, filepath.Join(t.TempDir(), "impact.db"))
	if err != nil {
		t.Fatal(err)
	}
	prev := handler.DHCPServices
	handler.DHCPServices = &handler.DHCPServiceContainer{DB: db, ActiveLeaseDB: live.DB}
	t.Cleanup(func() { handler.DHCPServices = prev; _ = live.Close() })
	if _, err := db.Exec(`INSERT INTO ipam_spaces(id,name) VALUES('s','impact');
 INSERT INTO ipam_subnets(id,space_id,name,cidr,kind) VALUES('net','s','test','192.0.2.0/24','SUBNET')`); err != nil {
		t.Fatal(err)
	}
	ds := configdraft.New(db)
	vs := configver.NewService(db)
	if err := vs.Register(configver.NewDHCPScopeAdapter()); err != nil {
		t.Fatal(err)
	}
	v2handler.SetDraftService(ds)
	v2handler.SetConfigverService(vs)
	t.Cleanup(func() {
		v2handler.SetDraftService(nil)
		v2handler.SetConfigverService(nil)
	})

	// A scope resource that the adapter can apply to.
	if _, err := db.Exec(`INSERT INTO dhcp_scopes (id, name, subnet, start_ip, end_ip)
		VALUES ('scope-pub', 'scope-pub', '192.0.2.0/24', '192.0.2.10', '192.0.2.20')`); err != nil {
		t.Fatal(err)
	}
	content := json.RawMessage(`{"schema":1,"name":"scope-pub","subnet":"192.0.2.0/24",` +
		`"start_ip":"192.0.2.10","end_ip":"192.0.2.200"}`)
	d, err := ds.Create("dhcp_scope", "scope-pub", 0, content, "alice")
	if err != nil {
		t.Fatal(err)
	}
	v, err := ds.ValidateCut(d.ID, d.Version, d.ContentHash, true, "", "alice")
	if err != nil {
		t.Fatal(err)
	}

	body, _ := json.Marshal(map[string]string{
		"draftId": d.ID, "draftVersion": "1", "validationId": v.ID,
		"contentHash": d.ContentHash, "expectedRevision": "0",
	})
	r := httptest.NewRequest(http.MethodPost, "/api/v2/config/publish", bytes.NewReader(body))
	r.Header.Set("Idempotency-Key", "idem-key-publish-001")
	rec := httptest.NewRecorder()
	v2handler.PublishDraft(rec, r)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc == "" || len(loc) < 20 {
		t.Fatalf("Location = %q, want a job URI", loc)
	}
	var job v2handler.Job
	if err := json.Unmarshal(rec.Body.Bytes(), &job); err != nil {
		t.Fatal(err)
	}
	if job.Status != "reconciling" || job.CommitState != "unknown" {
		t.Fatalf("job = %+v, want reconciling/unknown (the contract's pairing)", job)
	}
	if job.Result != nil || job.Problem != nil {
		t.Fatalf("an accepted job claimed a result or a problem: %+v", job)
	}

	dumpResponse(t, "postConfigPublish", rec.Body.Bytes())
	if _, err := time.Parse(time.RFC3339, job.CreatedAt); err != nil {
		t.Fatalf("createdAt = %q: %v", job.CreatedAt, err)
	}

	// A retry with the same key must replay the same job. configver prevents a
	// second revision, but without the v2 layer a second job id would be minted
	// and the client could not tell the two requests were one command.
	retry := httptest.NewRequest(http.MethodPost, "/api/v2/config/publish", bytes.NewReader(body))
	retry.Header.Set("Idempotency-Key", "idem-key-publish-001")
	rec2 := httptest.NewRecorder()
	v2handler.PublishDraft(rec2, retry)
	if rec2.Code != http.StatusAccepted {
		t.Fatalf("retry status = %d, body = %s", rec2.Code, rec2.Body.String())
	}
	if rec2.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatal("a retry was not marked as replayed")
	}
	var again v2handler.Job
	if err := json.Unmarshal(rec2.Body.Bytes(), &again); err != nil {
		t.Fatal(err)
	}
	if again.ID != job.ID {
		t.Fatalf("retry minted a second job: %s vs %s", again.ID, job.ID)
	}
	if rec2.Header().Get("Location") != rec.Header().Get("Location") {
		t.Fatalf("retry Location = %q, want %q",
			rec2.Header().Get("Location"), rec.Header().Get("Location"))
	}
}

// Expired validation is refused: a stale verdict must not authorize a publish.
func TestPublishRefusesAnExpiredValidation(t *testing.T) {
	db := newControlServices(t)
	ds := configdraft.New(db)
	vs := configver.NewService(db)
	if err := vs.Register(configver.NewDHCPScopeAdapter()); err != nil {
		t.Fatal(err)
	}
	v2handler.SetDraftService(ds)
	v2handler.SetConfigverService(vs)
	t.Cleanup(func() {
		v2handler.SetDraftService(nil)
		v2handler.SetConfigverService(nil)
	})
	ds.ValidationWindow = -time.Hour // already expired

	if _, err := db.Exec(`INSERT INTO dhcp_scopes (id, name, subnet, start_ip, end_ip)
		VALUES ('scope-exp', 'scope-exp', '192.0.2.0/24', '192.0.2.10', '192.0.2.20')`); err != nil {
		t.Fatal(err)
	}
	content := json.RawMessage(`{"schema":1,"name":"scope-exp","subnet":"192.0.2.0/24",` +
		`"start_ip":"192.0.2.10","end_ip":"192.0.2.200"}`)
	d, _ := ds.Create("dhcp_scope", "scope-exp", 0, content, "alice")
	v, _ := ds.ValidateCut(d.ID, d.Version, d.ContentHash, true, "", "alice")

	body, _ := json.Marshal(map[string]string{
		"draftId": d.ID, "draftVersion": "1", "validationId": v.ID,
		"contentHash": d.ContentHash, "expectedRevision": "0",
	})
	r := httptest.NewRequest(http.MethodPost, "/api/v2/config/publish", bytes.NewReader(body))
	r.Header.Set("Idempotency-Key", "idem-key-publish-expired")
	rec := httptest.NewRecorder()
	v2handler.PublishDraft(rec, r)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", rec.Code)
	}
}
