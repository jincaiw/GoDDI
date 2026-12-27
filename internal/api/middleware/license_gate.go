package middleware

import (
	"net/http"
	"strings"

	"github.com/jincaiw/GoDDI/internal/api/response"
	"github.com/jincaiw/GoDDI/internal/license"
)

// LicenseGate refuses control-plane writes once the licence has expired.
//
// The decision to stop writes and not the data plane is deliberate: a DDI
// product sits in front of a network, so stopping DHCP on expiry would take
// addresses away from every client at the next renewal. That is a worse outcome
// than an unlicensed install, and it would make expiry indistinguishable from an
// outage. So the gate is mounted on the management surface only, and the DHCP
// and DNS listeners never pass through it.
//
// What counts as a control-plane write:
//
//   - any method other than GET/HEAD/OPTIONS on the management API;
//   - except the session and licence endpoints themselves, because an operator
//     must be able to log in and install a new licence while expired. Locking
//     those would make the expiry unrecoverable without shell access.
//
// Reads, metrics, health and readiness are never gated: an operator has to be
// able to see why writes are refused.
func LicenseGate(decision license.Decision) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if decision.AllowWrites || !isControlPlaneWrite(r) || isLicenseExemptPath(r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}
			// 403 with the reason, not a bare 402/503: the console shows the
			// message, and an operator needs to know the data plane is still
			// serving so they do not start an unnecessary incident.
			response.Forbidden(w, decision.Reason)
		})
	}
}

// isControlPlaneWrite reports whether a request changes management state.
func isControlPlaneWrite(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	}
	return true
}

// isLicenseExemptPath reports whether a path must keep working while expired.
//
// These are the endpoints that let an operator recover: authenticate, end a
// session, and read or replace the licence. Refusing them would mean an expired
// installation could only be fixed by editing the database by hand.
func isLicenseExemptPath(path string) bool {
	// Necessary recovery must remain possible while expired: a backup restore
	// is how an operator recovers data, not a new commercial feature. The
	// whitelist is deliberately narrow and only admits restore endpoints.
	if strings.HasSuffix(path, "/restore") && (strings.HasPrefix(path, "/api/v1/backup/") ||
		strings.HasPrefix(path, "/api/v1/system/backups/") ||
		strings.HasPrefix(path, "/api/v1/ipam/spaces/") ||
		strings.HasPrefix(path, "/api/v1/ipam/subnets/")) {
		return true
	}
	switch {
	case path == "/api/v1/auth/login",
		path == "/api/v1/auth/init",
		path == "/api/v1/auth/refresh",
		path == "/api/v1/auth/logout":
		return true
	case path == "/api/v1/system/license",
		path == "/api/v1/system/license/install", path == "/api/v2/license/install":
		return true
	}
	return false
}
