package v2handler_test

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/config"
)

// chiRouter builds a minimal router so detail handlers see their URL params.
func chiRouter(routes map[string]http.HandlerFunc) http.Handler {
	r := chi.NewRouter()
	for pattern, h := range routes {
		r.Get(pattern, h)
		r.Patch(pattern, h)
		r.Post(pattern, h)
		r.Delete(pattern, h)
	}
	return r
}

// setDNSServicesDB points the shared DNS service container at a control-plane
// database. The scopes handler reads DHCP tables through that container.
func setDNSServicesDB(t *testing.T, db *sql.DB) {
	t.Helper()
	previous := handler.DNSServices
	handler.DNSServices = &handler.DNSServiceContainer{DB: db, Config: &config.Config{}}
	t.Cleanup(func() { handler.DNSServices = previous })
}

// setIPAMServicesDB points the shared IPAM container at a control-plane DB.
func setIPAMServicesDB(t *testing.T, db *sql.DB) {
	t.Helper()
	previous := handler.IPAMServices
	handler.IPAMServices = &handler.IPAMServiceContainer{DB: db}
	t.Cleanup(func() { handler.IPAMServices = previous })
}

// dumpResponse writes a real handler response for the external contract
// checker. It is a no-op unless V38_RESPONSE_DUMP is set, so normal test runs
// are unaffected. The file is named after the contract operationId.
func dumpResponse(t *testing.T, operationID string, body []byte) {
	t.Helper()
	dir := os.Getenv("V38_RESPONSE_DUMP")
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("creating the response dump dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, operationID+".json"), body, 0o644); err != nil {
		t.Fatalf("dumping a response: %v", err)
	}
}

// dumpProblem writes a real error response for the external contract checker.
// Files are prefixed "problem-" so the checker validates them against the
// Problem schema rather than a success-response schema.
func dumpProblem(t *testing.T, name string, rec *httptest.ResponseRecorder) {
	t.Helper()
	dir := os.Getenv("V38_RESPONSE_DUMP")
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("creating the problem dump dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "problem-"+name+".json"), rec.Body.Bytes(), 0o644); err != nil {
		t.Fatalf("dumping a problem: %v", err)
	}
}
