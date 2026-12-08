package v2handler_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jincaiw/GoDDI/internal/api/v2handler"
	"github.com/jincaiw/GoDDI/internal/configdraft"
	"github.com/jincaiw/GoDDI/internal/configver"
)

// A rollback creates a draft from a historical revision and activates nothing.
// The restored content must still go through validate and publish.
func TestRollbackCreatesADraftWithoutActivating(t *testing.T) {
	db := newControlServices(t)
	ds := configdraft.New(db)
	vs := configver.NewService(db)
	if err := vs.Register(configver.NewDHCPScopeAdapter()); err != nil {
		t.Fatal(err)
	}
	vs.SetDraftCreator(ds)
	v2handler.SetDraftService(ds)
	v2handler.SetConfigverService(vs)
	t.Cleanup(func() {
		v2handler.SetDraftService(nil)
		v2handler.SetConfigverService(nil)
	})

	if _, err := db.Exec(`INSERT INTO dhcp_scopes (id, name, subnet, start_ip, end_ip)
		VALUES ('scope-rb', 'scope-rb', '192.0.2.0/24', '192.0.2.10', '192.0.2.20')`); err != nil {
		t.Fatal(err)
	}
	content := json.RawMessage(`{"schema":1,"name":"scope-rb","subnet":"192.0.2.0/24",` +
		`"start_ip":"192.0.2.10","end_ip":"192.0.2.200"}`)
	res, err := vs.Publish(configver.PublishRequest{
		ResourceType: configver.ResourceDHCPScope, ResourceID: "scope-rb",
		Content: content, ExpectedRevision: 0, Actor: "alice",
	})
	if err != nil {
		t.Fatal(err)
	}

	body, _ := json.Marshal(map[string]string{
		"revisionId": res.Revision.ID, "expectedRevision": "1", "reason": "bad rollout",
	})
	r := httptest.NewRequest(http.MethodPost, "/api/v2/config/rollback", bytes.NewReader(body))
	r.Header.Set("Idempotency-Key", "idem-key-rollback-001")
	rec := httptest.NewRecorder()
	v2handler.RollbackConfig(rec, r)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Draft-ETag") == "" {
		t.Fatal("no X-Draft-ETag on the rollback draft")
	}
	var d v2handler.Draft
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
		t.Fatal(err)
	}

	dumpResponse(t, "postConfigRollback", rec.Body.Bytes())
	if d.ID == "" || d.State == "published" {
		t.Fatalf("draft = %+v, want an unpublished draft", d)
	}
	// No new revision was created: the rollback only produced a draft.
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM config_revisions`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("revisions = %d, want 1 (rollback must not activate)", count)
	}
}
