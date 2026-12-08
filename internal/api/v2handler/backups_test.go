package v2handler_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/api/v2handler"
	"github.com/jincaiw/GoDDI/internal/backup"
)

// kind is an enum with only config and dr. A "security" backup is a config
// snapshot and must not be reported as dr, which would claim a recovery
// guarantee the job does not provide.
func TestListBackupsMapsKindAndTimestamp(t *testing.T) {
	// Seeding needs the control DB; fetch it back from the manager container
	// by reusing the helper's database through a direct query.
	db := newControlServices(t)
	mgr := backup.NewManager(db, t.TempDir(), "test")
	previous := handler.SystemServices
	handler.SystemServices = &handler.SystemServiceContainer{DB: db, BackupMgr: mgr}
	t.Cleanup(func() { handler.SystemServices = previous })

	for _, typ := range []string{"config", "security"} {
		id := uuid.New().String()
		if _, err := db.Exec(`
			INSERT INTO backup_jobs (id, type, status, created_at)
			VALUES (?, ?, 'completed', '2026-01-01 00:00:00')`, id, typ); err != nil {
			t.Fatal(err)
		}
	}

	rec := httptest.NewRecorder()
	v2handler.ListBackups(rec, httptest.NewRequest(http.MethodGet, "/api/v2/system/backups", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Items []v2handler.Backup `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}

	dumpResponse(t, "getSystemBackups", rec.Body.Bytes())
	if len(body.Items) != 2 {
		t.Fatalf("items = %d, want 2", len(body.Items))
	}
	kinds := map[string]bool{}
	for _, it := range body.Items {
		kinds[it.Kind] = true
		if it.State != "completed" {
			t.Fatalf("state = %q", it.State)
		}
		if _, err := time.Parse(time.RFC3339, it.CreatedAt); err != nil {
			t.Fatalf("createdAt = %q is not RFC 3339: %v", it.CreatedAt, err)
		}
		if it.ManifestHash != "" {
			t.Fatalf("a manifest hash was invented: %q", it.ManifestHash)
		}
	}
	if !kinds["config"] {
		t.Fatalf("no config backup: %v", kinds)
	}
}

// A backup with no manifest omits the optional hash rather than reporting a
// value computed from metadata, which would not be a manifest hash.
func TestABackupWithoutAManifestOmitsTheHash(t *testing.T) {
	db := newControlServices(t)
	mgr := backup.NewManager(db, t.TempDir(), "test")
	previous := handler.SystemServices
	handler.SystemServices = &handler.SystemServiceContainer{DB: db, BackupMgr: mgr}
	t.Cleanup(func() { handler.SystemServices = previous })

	id := uuid.New().String()
	if _, err := db.Exec(`
		INSERT INTO backup_jobs (id, type, status, created_at)
		VALUES (?, 'config', 'completed', '2026-01-01 00:00:00')`, id); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/system/backups/{id}": v2handler.GetBackup,
	})
	h.ServeHTTP(rec, chiReq("/api/v2/system/backups/"+id))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var raw map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if len(raw) != 4 {
		t.Fatalf("backup has %d properties, want the 4 declared: %v", len(raw), raw)
	}
	if _, ok := raw["manifestHash"]; ok {
		t.Fatal("a backup without a manifest reported a manifest hash")
	}
}
