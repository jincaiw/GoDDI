package api

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

// Check the mounted router, not just documentation. Public authentication
// exchanges have separate protocol tests and don't require an existing session.
func TestManagementRoutesRejectAnonymousRequests(t *testing.T) {
	router := apiRouterFixture(t)
	param := regexp.MustCompile(`\{[^}]+\}`)
	checked := map[string]int{}
	err := chi.Walk(router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if !strings.HasPrefix(route, "/api/v1/") && !strings.HasPrefix(route, "/api/v2/") {
			return nil
		}
		switch method + " " + route {
		case "GET /api/v1/openapi.json": // Public only when ExposeOpenAPI is enabled by the fixture.
			return nil
		case "GET /api/v1/auth/oidc", "GET /api/v1/auth/oidc/start",
			"GET /api/v1/auth/oidc/callback", "POST /api/v1/auth/oidc/complete":
			want := http.StatusServiceUnavailable
			if route == "/api/v1/auth/oidc" {
				want = http.StatusOK
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(method, route, nil))
			if rec.Code != want || rec.Header().Get("Location") != "" || rec.Header().Get("Set-Cookie") != "" ||
				strings.Contains(rec.Body.String(), "token") || (want == http.StatusOK && !strings.Contains(rec.Body.String(), `"enabled":false`)) {
				t.Errorf("disabled endpoint %s %s: %d %s", method, route, rec.Code, rec.Body)
			}
			return nil
		case "POST /api/v1/auth/init", "POST /api/v1/auth/login", "POST /api/v1/auth/refresh",
			"GET /api/v2/auth/preflight", "POST /api/v2/auth/login", "POST /api/v2/auth/mfa/enroll",
			"POST /api/v2/auth/mfa/confirm", "POST /api/v2/auth/mfa/verify":
			return nil
		}
		path := param.ReplaceAllString(route, "1")
		req := httptest.NewRequest(method, path, nil)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		t.Logf("anonymous %s %s %d", method, route, rec.Code)
		if rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
			t.Errorf("%s %s: anonymous status %d", method, route, rec.Code)
		}
		checked[route[:7]]++
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked["/api/v1"] == 0 || checked["/api/v2"] == 0 {
		t.Fatalf("missing API routes: %v", checked)
	}
}
