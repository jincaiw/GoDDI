package v2handler_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/api/v2handler"
	"github.com/jincaiw/GoDDI/internal/backup"
)

func TestCreateBackupReturnsSucceededJob(t *testing.T) {
	db := newControlServices(t)
	mgr := backup.NewManager(db, t.TempDir(), "test")
	previous := handler.SystemServices
	handler.SystemServices = &handler.SystemServiceContainer{DB: db, BackupMgr: mgr}
	t.Cleanup(func() { handler.SystemServices = previous })

	r := httptest.NewRequest(http.MethodPost, "/api/v2/system/backups",
		bytes.NewBufferString(`{"kind":"config"}`))
	r.Header.Set("Idempotency-Key", "idem-key-create-backup-001")
	rec := httptest.NewRecorder()
	v2handler.CreateBackup(rec, r)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Location") == "" {
		t.Fatal("no Location for the job")
	}
	var job v2handler.Job
	if err := json.Unmarshal(rec.Body.Bytes(), &job); err != nil {
		t.Fatal(err)
	}
	if job.Status != "succeeded" || job.CommitState != "committed" {
		t.Fatalf("job = %+v, want succeeded/committed", job)
	}
	result, ok := job.Result.(map[string]any)
	if !ok || result["kind"] != "backup" {
		t.Fatalf("result = %+v", job.Result)
	}
	if job.Problem != nil {
		t.Fatalf("a succeeded job has a problem: %v", job.Problem)
	}
	dumpResponse(t, "postSystemBackups", rec.Body.Bytes())
}

// dr has no product implementation. Reporting a config snapshot as dr would
// claim a recovery guarantee the backup does not provide.
func TestCreateBackupRefusesDR(t *testing.T) {
	db := newControlServices(t)
	mgr := backup.NewManager(db, t.TempDir(), "test")
	previous := handler.SystemServices
	handler.SystemServices = &handler.SystemServiceContainer{DB: db, BackupMgr: mgr}
	t.Cleanup(func() { handler.SystemServices = previous })

	r := httptest.NewRequest(http.MethodPost, "/api/v2/system/backups",
		bytes.NewBufferString(`{"kind":"dr"}`))
	r.Header.Set("Idempotency-Key", "idem-key-create-backup-dr")
	rec := httptest.NewRecorder()
	v2handler.CreateBackup(rec, r)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}
