package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/config"
	"github.com/jincaiw/GoDDI/internal/database"
	"github.com/jincaiw/GoDDI/internal/rbac"
)

func newV2RouterEnv(t *testing.T) http.Handler {
	t.Helper()
	dbh, err := database.New(config.DatabaseConfig{
		Driver: "sqlite",
		DSN:    filepath.Join(t.TempDir(), "v2-route.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dbh.Close() })
	if err := dbh.RunMigrations(filepath.Join("..", "..", "migrations")); err != nil {
		t.Fatal(err)
	}
	if err := rbac.NewRBACManager(dbh.DB).InitializePredefinedData(); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	cfg.Security.JWTSecret = "v2-route-test-secret-0123456789"
	cfg.Security.LoginRateLimit = 1000
	cfg.Security.LoginRateWindow = 60
	// A clean router with no services installed: the v2 routes must still be
	// registered, and must refuse an unauthenticated caller before they touch a
	// service.
	previousDNS, previousIPAM := handler.DNSServices, handler.IPAMServices
	handler.DNSServices, handler.IPAMServices = nil, nil
	t.Cleanup(func() {
		handler.DNSServices, handler.IPAMServices = previousDNS, previousIPAM
	})
	return NewRouter(cfg, dbh)
}

// The v2 routes must be mounted: an unauthenticated request is a 401 from the
// authentication middleware, not the SPA's catch-all 200 text/html answer.
// A router that silently fell through would break every v2 client.
func TestV2RoutesAreMountedAndProtected(t *testing.T) {
	h := newV2RouterEnv(t)
	for _, path := range []string{
		"/api/v2/dns/zones",
		"/api/v2/dns/records",
		"/api/v2/ipam/subnets",
	} {
		t.Run(path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
				t.Fatalf("status = %d, body = %s; want an auth refusal from a mounted v2 route",
					rec.Code, rec.Body.String())
			}
			if ct := rec.Header().Get("Content-Type"); ct != "" &&
				len(ct) >= 9 && ct[:9] == "text/html" {
				t.Fatal("the v2 route fell through to the SPA catch-all")
			}
		})
	}
}

// An unknown v2 path must be a JSON 404, never the SPA: an API client needs a
// machine-readable answer for a path this build does not serve.
func TestUnknownV2PathReturnsJSON404(t *testing.T) {
	h := newV2RouterEnv(t)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v2/does-not-exist", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("a 404 body is not JSON: %s", rec.Body.String())
	}
}
