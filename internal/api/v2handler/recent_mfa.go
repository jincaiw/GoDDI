package v2handler

import (
	"database/sql"
	"net/http"
	"time"

	"github.com/jincaiw/GoDDI/internal/rbac"
)

// RecentMFA requires a real browser session with an MFA proof recorded by
// /auth/reauth within the configured window. A service-account token has no
// session and is rejected: it must not substitute for a human's reauth.
func RecentMFA(db *sql.DB, window time.Duration) func(http.Handler) http.Handler {
	if window <= 0 {
		window = 5 * time.Minute
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sessionID := rbac.GetSessionID(r.Context())
			userID := rbac.GetUserID(r.Context())
			if sessionID == "" || userID == "" {
				writeV2Error(w, http.StatusForbidden,
					"a browser session with recent MFA is required")
				return
			}
			var verified, expires string
			if err := db.QueryRow(`SELECT verified_at, expires_at FROM security_recent_mfa
				WHERE session_id = ? AND user_id = ?`, sessionID, userID).
				Scan(&verified, &expires); err != nil {
				writeV2Error(w, http.StatusForbidden, "recent MFA proof is required")
				return
			}
			verifiedAt, verifiedErr := time.Parse(time.RFC3339, verified)
			expiresAt, expiresErr := time.Parse(time.RFC3339, expires)
			now := time.Now()
			if verifiedErr != nil || expiresErr != nil || !now.Before(expiresAt) ||
				verifiedAt.After(now.Add(window)) || now.Sub(verifiedAt) > window ||
				expiresAt.Sub(verifiedAt) > window {
				// T063: the proof is bounded by both its observation time and
				// its stored expiry. A row with a 24h-old verification or an
				// inflated expiry cannot become a high-risk authorisation.
				writeV2Error(w, http.StatusForbidden, "the MFA proof is outside the recent window")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// RecordRecentMFA is called after a successful /auth/reauth on the same
// session. The row is scoped to both session and user so a token stolen from
// another principal cannot replay it.
func RecordRecentMFA(db *sql.DB, sessionID, userID string, window time.Duration) error {
	if window <= 0 {
		window = 5 * time.Minute
	}
	now := time.Now().UTC()
	_, err := db.Exec(`INSERT INTO security_recent_mfa (session_id, user_id, verified_at, expires_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(session_id) DO UPDATE SET user_id = excluded.user_id,
			verified_at = excluded.verified_at, expires_at = excluded.expires_at`,
		sessionID, userID, now.Format(time.RFC3339),
		now.Add(window).Format(time.RFC3339))
	return err
}
