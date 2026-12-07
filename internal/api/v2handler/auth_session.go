package v2handler

import (
	"net/http"
	"strings"
	"time"

	"github.com/jincaiw/GoDDI/internal/api/middleware"
	"github.com/jincaiw/GoDDI/internal/auth"
	"github.com/jincaiw/GoDDI/internal/rbac"
)

// AuthSession is the v2 Session object.
type AuthSession struct {
	UserID      string  `json:"userId"`
	State       string  `json:"state"`
	MFARequired bool    `json:"mfaRequired"`
	ChallengeID *string `json:"challengeId"`
	ExpiresAt   string  `json:"expiresAt"`
	CSRFToken   string  `json:"csrfToken"`
}

// sessionDeps holds what the bootstrap injects so the handler can produce a
// real CSRF token and read the real session expiry.
type sessionDeps struct {
	csrfKey    []byte
	sessionMgr *auth.SessionManager
}

var v2SessionDeps sessionDeps

// SetSessionDeps installs the session dependencies for /api/v2/auth/session.
func SetSessionDeps(csrfKey []byte, sessionMgr *auth.SessionManager) {
	v2SessionDeps = sessionDeps{csrfKey: csrfKey, sessionMgr: sessionMgr}
}

// GetAuthSession handles GET /api/v2/auth/session.
//
// It reports only the authenticated state, because that is the only state a
// request that passed the Authentication middleware can be in. An API token
// call has no session context; reporting a session for it would be a fiction,
// so it is refused.
func GetAuthSession(w http.ResponseWriter, r *http.Request) {
	userID := rbac.GetUserID(r.Context())
	sessionID := rbac.GetSessionID(r.Context())
	if userID == "" || sessionID == "" {
		writeV2Error(w, http.StatusForbidden,
			"this credential has no session; an API token is not a browser session")
		return
	}
	if len(v2SessionDeps.csrfKey) == 0 || v2SessionDeps.sessionMgr == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "session services are not available")
		return
	}
	session, err := v2SessionDeps.sessionMgr.GetSessionByID(sessionID)
	if err != nil {
		writeV2Error(w, http.StatusUnauthorized, "the session no longer exists")
		return
	}
	// A session whose user no longer matches the token's identity is not a
	// session for this caller.
	if session.UserID != userID {
		writeV2Error(w, http.StatusForbidden, "the session belongs to another user")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeV2JSON(w, http.StatusOK, AuthSession{
		UserID: userID, State: "authenticated",
		MFARequired: false, ChallengeID: nil,
		ExpiresAt: session.ExpiresAt.UTC().Format(time.RFC3339),
		CSRFToken: strings.TrimSpace(middleware.GenerateCSRFToken(
			v2SessionDeps.csrfKey, sessionID)),
	})
}
