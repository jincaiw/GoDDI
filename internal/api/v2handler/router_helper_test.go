package v2handler_test

import (
	"database/sql"
	"net/http"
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
