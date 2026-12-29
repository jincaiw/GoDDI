package handler

import (
	"net/http"
	"strings"

	"github.com/jincaiw/GoDDI/internal/api/response"
	"github.com/jincaiw/GoDDI/internal/auth"
	"github.com/jincaiw/GoDDI/internal/rbac"
)

// A later grant must require a fresh exchange. Drop the upstream identity
// even if the local session store or audit log is temporarily unavailable.
func (h *Handlers) endSSO(r *http.Request, claims *auth.Claims, reason string) {
	h.OIDC.Forget(claims.SessionID)
	logAuditError("oidc-session", h.sessMgr.DeleteSession(claims.SessionID))
	logAuditError("oidc", h.ssoEvent(r, claims.UserID, claims.Username, false, reason))
}

// CurrentAuthority replaces the role list in a signed token with live role
// memberships before any object ACL, list, export or mutation sees it.
func (h *Handlers) CurrentAuthority(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := rbac.GetUserID(r.Context())
		claims := rbac.GetClaims(r.Context())
		var ceiling map[string]bool
		if claims != nil && claims.Federated {
			if r.URL.Path == "/api/v1/auth/logout" {
				next.ServeHTTP(w, r)
				return
			}
			if h.LocalAllowed(user, claims.Username) {
				h.endSSO(r, claims, "identity binding changed")
				response.Unauthorized(w, "SSO session unavailable")
				return
			}
			var err error
			ceiling, err = h.OIDC.Recheck(r.Context(), claims.SessionID, user)
			if err != nil {
				if r.Context().Err() == nil {
					h.endSSO(r, claims, "membership unavailable or revoked")
				}
				response.Unauthorized(w, "SSO membership unavailable")
				return
			}
			if strings.HasPrefix(r.URL.Path, "/api/v1/auth/totp") || r.URL.Path == "/api/v1/auth/change-password" || strings.HasPrefix(r.URL.Path, "/api/v1/tokens") || strings.HasPrefix(r.URL.Path, "/api/v2/auth/mfa") || strings.HasPrefix(r.URL.Path, "/api/v2/security/tokens") {
				response.Forbidden(w, "Local credentials cannot be managed through SSO")
				return
			}
		} else if !h.LocalAllowed(user, rbac.GetUsername(r.Context())) {
			response.Unauthorized(w, "Sign in with the configured identity provider")
			return
		}
		a, err := h.rbacMgr.Resolve(r.Context(), user, ceiling, rbac.GetAPIToken(r.Context()))
		if err != nil {
			response.ServiceUnavailable(w, "Role membership unavailable", nil)
			return
		}
		if ceiling != nil && len(a.Roles) == 0 {
			h.endSSO(r, claims, "local role grant revoked")
			response.Unauthorized(w, "No mapped role remains")
			return
		}
		next.ServeHTTP(w, r.WithContext(rbac.WithAccess(r.Context(), a)))
	})
}
