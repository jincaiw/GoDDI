package v2handler_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/api/v2handler"
)

func newJobsEnv(t *testing.T) string {
	t.Helper()
	db := newControlServices(t)
	previous := handler.SystemServices
	handler.SystemServices = &handler.SystemServiceContainer{DB: db}
	t.Cleanup(func() { handler.SystemServices = previous })
	return ""
}

// A job read back from storage reflects what was durably accepted. result and
// problem stay null for a pending job -- never empty objects a client could
// mistake for a real result.
func TestGetJobReflectsTheStoredState(t *testing.T) {
	db := newControlServices(t)
	previous := handler.SystemServices
	handler.SystemServices = &handler.SystemServiceContainer{DB: db}
	t.Cleanup(func() { handler.SystemServices = previous })

	id := uuid.New().String()
	if _, err := db.Exec(`
		INSERT INTO v2_jobs (job_id, request_id, status, commit_state, created_at, updated_at)
		VALUES (?, 'idem-key-job-001', 'running', 'committed', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`,
		id); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/jobs/{id}": v2handler.GetJob,
	})
	h.ServeHTTP(rec, chiReq("/api/v2/jobs/"+id))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var raw map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}

	dumpResponse(t, "getJobsId", rec.Body.Bytes())
	for _, k := range []string{"id", "status", "requestId", "createdAt",
		"updatedAt", "result", "problem", "commitState"} {
		if _, ok := raw[k]; !ok {
			t.Fatalf("job is missing %q: %v", k, raw)
		}
	}
	if len(raw) != 8 {
		t.Fatalf("job has %d properties, want 8: %v", len(raw), raw)
	}
	if raw["status"] != "running" || raw["commitState"] != "committed" {
		t.Fatalf("job = %v", raw)
	}
	if raw["result"] != nil || raw["problem"] != nil {
		t.Fatalf("a pending job has non-null result/problem: %v", raw)
	}
}

// A non-UUID id is refused; a missing job is a 404 problem.
func TestJobRefusals(t *testing.T) {
	newJobsEnv(t)
	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/jobs/{id}": v2handler.GetJob,
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, chiReq("/api/v2/jobs/not-a-uuid"))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("non-UUID status = %d", rec.Code)
	}
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, chiReq("/api/v2/jobs/"+uuid.New().String()))
	if rec2.Code != http.StatusNotFound {
		t.Fatalf("missing status = %d", rec2.Code)
	}
}
