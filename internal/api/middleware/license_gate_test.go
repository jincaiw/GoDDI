package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jincaiw/GoDDI/internal/license"
)

func gateFor(allow bool) func(http.Handler) http.Handler {
	return LicenseGate(license.Decision{
		Status:      license.StatusExpired,
		AllowWrites: allow,
		Reason:      "the licence has expired; DHCP and DNS keep serving, configuration changes are refused until a new licence is installed",
	})
}

func runGate(t *testing.T, gate func(http.Handler) http.Handler, method, path string) int {
	t.Helper()
	called := false
	h := gate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	if rec.Code == http.StatusOK && !called {
		t.Fatalf("%s %s passed the gate without reaching the handler", method, path)
	}
	return rec.Code
}

// Once expired, a configuration write is refused. This is the whole point of
// the gate.
func TestExpiredLicenseRefusesWrites(t *testing.T) {
	gate := gateFor(false)
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/api/v1/dhcp/scopes"},
		{http.MethodPut, "/api/v1/dns/zones/z1"},
		{http.MethodDelete, "/api/v1/ipam/subnets/s1"},
		{http.MethodPatch, "/api/v1/settings"},
	} {
		if code := runGate(t, gate, tc.method, tc.path); code != http.StatusForbidden {
			t.Fatalf("%s %s = %d, want 403", tc.method, tc.path, code)
		}
	}
}

// Reads must keep working: an operator has to see why writes are refused.
func TestExpiredLicenseAllowsReads(t *testing.T) {
	gate := gateFor(false)
	for _, path := range []string{"/api/v1/dhcp/scopes", "/api/v1/dns/zones", "/api/v1/metrics", "/health"} {
		if code := runGate(t, gate, http.MethodGet, path); code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", path, code)
		}
	}
}

// The recovery endpoints stay open, or an expired installation could only be
// fixed by editing the database by hand.
func TestExpiredLicenseStillAllowsLoginAndLicenceInstall(t *testing.T) {
	gate := gateFor(false)
	for _, path := range []string{
		"/api/v1/auth/login",
		"/api/v1/auth/refresh",
		"/api/v1/auth/logout",
		"/api/v1/system/license",
		"/api/v1/system/license/install",
	} {
		if code := runGate(t, gate, http.MethodPost, path); code != http.StatusOK {
			t.Fatalf("POST %s = %d, want 200 while expired", path, code)
		}
	}
}

// A valid or unlicensed installation is not gated at all.
func TestAllowedWritesPassThrough(t *testing.T) {
	gate := gateFor(true)
	if code := runGate(t, gate, http.MethodPost, "/api/v1/dhcp/scopes"); code != http.StatusOK {
		t.Fatalf("an allowed write = %d, want 200", code)
	}
}

func TestExpiredV2OnlyRenewal(t *testing.T) {
	for path, want := range map[string]int{"/api/v2/license/install": 200, "/api/v2/license/install/": 403, "/api/v2/system/restore-execute": 403, "/api/v2/cluster/takeover-execute": 403} {
		if got := runGate(t, gateFor(false), http.MethodPost, path); got != want {
			t.Fatalf("%s got %d", path, got)
		}
	}
}
