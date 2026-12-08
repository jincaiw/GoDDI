package v2handler

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/middleware"
	"github.com/jincaiw/GoDDI/internal/auth"
	"github.com/jincaiw/GoDDI/internal/rbac"
)

// AuthDeps carries the real services the v2 auth endpoints need. The
// bootstrap installs them before the router accepts requests.
type AuthDeps struct {
	DB         *sql.DB
	CSRFKey    []byte
	Sessions   *auth.SessionManager
	TOTP       *auth.TOTPManager
	AuditLogin func(userID, username, authType, sourceIP, userAgent string, success bool, reason string) error
	RateLimit  *auth.RateLimiter
}

var (
	authMu   sync.RWMutex
	authDeps AuthDeps
)

// SetAuthDeps installs the v2 auth services.
func SetAuthDeps(d AuthDeps) {
	authMu.Lock()
	defer authMu.Unlock()
	authDeps = d
}

func currentAuthDeps() AuthDeps {
	authMu.RLock()
	defer authMu.RUnlock()
	return authDeps
}

// authChallenge is a one-time preauth context. It never grants authority:
// a successful login only produces another challenge that must be exchanged
// through MFA before a session token is issued.
type authChallenge struct {
	userID   string
	username string
	kind     string // enroll_required | mfa_pending
	secret   string // only set while enroll_required
	expires  time.Time
	used     bool
	issued   bool // enrollment secret has been shown once
}

var (
	challengeMu sync.Mutex
	challenges  = map[string]*authChallenge{}
)

func newChallenge(c authChallenge) string {
	id := uuid.New().String()
	c.expires = time.Now().Add(5 * time.Minute)
	challengeMu.Lock()
	challenges[id] = &c
	challengeMu.Unlock()
	return id
}

func takeChallenge(id string) (*authChallenge, bool) {
	challengeMu.Lock()
	defer challengeMu.Unlock()
	c, ok := challenges[id]
	if !ok || c.used || time.Now().After(c.expires) {
		return nil, false
	}
	c.used = true
	delete(challenges, id)
	return c, true
}

// sessionBody builds the contract's Session object. A challenge state never
// carries a session token; only the authenticated state does.
// auditAuth records an authentication event without ever writing a password,
// code or secret. The middleware does not see preauth routes, so auth steps
// must log themselves.
func auditAuth(r *http.Request, userID, username, kind string, success bool, reason string) {
	if d := currentAuthDeps(); d.AuditLogin != nil {
		d.AuditLogin(userID, username, kind, r.RemoteAddr, r.UserAgent(), success, reason)
	}
}

func sessionBody(userID, state, challengeID, expiresAt, csrf string) map[string]any {
	challengeValue := any(nil)
	if challengeID != "" {
		challengeValue = challengeID
	}
	return map[string]any{
		"userId": userID, "state": state, "mfaRequired": state != "authenticated",
		"challengeId": challengeValue, "expiresAt": expiresAt, "csrfToken": csrf,
	}
}

// Preflight handles GET /api/v2/auth/preflight.
func Preflight(w http.ResponseWriter, r *http.Request) {
	d := currentAuthDeps()
	if len(d.CSRFKey) == 0 {
		writeV2Error(w, http.StatusServiceUnavailable, "auth services are not available")
		return
	}
	preID := uuid.New().String()
	w.Header().Set("Cache-Control", "no-store")
	writeV2JSON(w, http.StatusOK, map[string]any{
		"csrfToken": middleware.GenerateCSRFToken(d.CSRFKey, preID),
		"expiresAt": time.Now().Add(5 * time.Minute).UTC().Format(time.RFC3339),
	})
}

// Login handles POST /api/v2/auth/login.
func Login(w http.ResponseWriter, r *http.Request) {
	d := currentAuthDeps()
	if d.DB == nil || d.Sessions == nil || d.TOTP == nil || len(d.CSRFKey) == 0 {
		writeV2Error(w, http.StatusServiceUnavailable, "auth services are not available")
		return
	}
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a JSON body is required")
		return
	}
	body.Username = strings.TrimSpace(body.Username)
	if body.Username == "" || body.Password == "" {
		writeV2Error(w, http.StatusBadRequest, "username and password are required")
		return
	}
	if d.RateLimit != nil {
		allowed, err := d.RateLimit.CheckLoginRate(body.Username, r.RemoteAddr)
		if err != nil {
			writeV2Error(w, http.StatusInternalServerError, "checking the login rate limit failed")
			return
		}
		if !allowed {
			writeV2Error(w, http.StatusTooManyRequests, "too many login attempts")
			return
		}
	}
	var userID, hash string
	var enabled bool
	failed := func() {
		if d.RateLimit != nil {
			_ = d.RateLimit.RecordFailedLogin(body.Username, r.RemoteAddr)
		}
		auditAuth(r, "", body.Username, "password", false, "invalid credentials")
	}
	if err := d.DB.QueryRow(`SELECT id, password_hash, enabled FROM users WHERE username = ?`,
		body.Username).Scan(&userID, &hash, &enabled); err != nil {
		failed()
		// Do not distinguish unknown users from a wrong password.
		writeV2Error(w, http.StatusUnauthorized, "invalid credentials")
		return
	}
	if !enabled {
		failed()
		writeV2Error(w, http.StatusUnauthorized, "invalid credentials")
		return
	}
	ok, err := auth.VerifyPassword(hash, body.Password)
	if err != nil || !ok {
		failed()
		writeV2Error(w, http.StatusUnauthorized, "invalid credentials")
		return
	}
	enabledMFA, err := d.TOTP.IsTOTPEnabled(userID)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading the MFA state failed")
		return
	}
	kind := "mfa_pending"
	var secret string
	if !enabledMFA {
		kind = "enroll_required"
		secret, _, err = d.TOTP.GenerateTOTPSecret(userID, body.Username)
		if err != nil {
			writeV2Error(w, http.StatusInternalServerError, "preparing MFA enrollment failed")
			return
		}
	}
	auditAuth(r, userID, body.Username, "password", true, "password verified; MFA challenge issued")
	id := newChallenge(authChallenge{userID: userID, username: body.Username,
		kind: kind, secret: secret})
	expires := time.Now().Add(5 * time.Minute).UTC().Format(time.RFC3339)
	w.Header().Set("Cache-Control", "no-store")
	writeV2JSON(w, http.StatusOK,
		sessionBody(userID, kind, id, expires, middleware.GenerateCSRFToken(d.CSRFKey, id)))
}

// MfaEnroll handles POST /api/v2/auth/mfa/enroll. It may be called once for a
// given enroll_required challenge; the secret is never emitted again.
func MfaEnroll(w http.ResponseWriter, r *http.Request) {
	d := currentAuthDeps()
	if d.TOTP == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "auth services are not available")
		return
	}
	var body struct {
		ChallengeID string `json:"challengeId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a JSON body is required")
		return
	}
	id, err := uuid.Parse(body.ChallengeID)
	if err != nil {
		writeV2Error(w, http.StatusBadRequest, "challengeId must be a UUID")
		return
	}
	challengeMu.Lock()
	c, ok := challenges[id.String()]
	if !ok || c.used || c.kind != "enroll_required" || c.issued ||
		time.Now().After(c.expires) {
		challengeMu.Unlock()
		writeV2Error(w, http.StatusConflict, "the enrollment challenge is not usable")
		return
	}
	// The secret is output exactly once, but the challenge stays pending for
	// confirm: enrollment and confirmation are two steps of the same context.
	c.issued = true
	challengeMu.Unlock()
	_, otpauth, err := d.TOTP.GenerateTOTPSecret(c.userID, c.username)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "preparing MFA enrollment failed")
		return
	}
	auditAuth(r, c.userID, c.username, "mfa_enroll", true, "enrollment secret issued once")
	w.Header().Set("Cache-Control", "no-store")
	writeV2JSON(w, http.StatusOK, map[string]any{
		"challengeId": id.String(), "otpauthUri": otpauth,
		"expiresAt": time.Now().Add(5 * time.Minute).UTC().Format(time.RFC3339),
	})
}

// MfaConfirm and MfaVerify share the same one-time code exchange.
func mfaCode(w http.ResponseWriter, r *http.Request, requireEnroll bool) {
	d := currentAuthDeps()
	if d.TOTP == nil || d.Sessions == nil || len(d.CSRFKey) == 0 {
		writeV2Error(w, http.StatusServiceUnavailable, "auth services are not available")
		return
	}
	var body struct {
		ChallengeID string `json:"challengeId"`
		Code        string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a JSON body is required")
		return
	}
	id, err := uuid.Parse(body.ChallengeID)
	if err != nil {
		writeV2Error(w, http.StatusBadRequest, "challengeId must be a UUID")
		return
	}
	// Check the challenge kind before consuming it. Otherwise a single wrong
	// protocol (verify on an enroll challenge, or confirm on a pending one)
	// would burn a legitimate challenge and deny the operator their own MFA.
	challengeMu.Lock()
	c, ok := challenges[id.String()]
	if !ok || c.used || time.Now().After(c.expires) ||
		(c.kind == "enroll_required") != requireEnroll {
		challengeMu.Unlock()
		writeV2Error(w, http.StatusConflict, "the MFA challenge is not usable")
		return
	}
	c.used = true
	delete(challenges, id.String())
	challengeMu.Unlock()
	secret, err := d.TOTP.GetTOTPSecret(c.userID)
	if err != nil || secret == "" {
		writeV2Error(w, http.StatusConflict, "no MFA secret is pending for this user")
		return
	}
	if !auth.VerifyTOTP(secret, body.Code) {
		recovery, _ := d.TOTP.VerifyRecoveryCode(c.userID, body.Code)
		if !recovery {
			writeV2Error(w, http.StatusUnauthorized, "invalid MFA code")
			return
		}
	}
	if requireEnroll {
		if err := d.TOTP.EnableTOTP(c.userID, secret); err != nil {
			writeV2Error(w, http.StatusInternalServerError, "activating MFA failed")
			return
		}
	}
	auditAuth(r, c.userID, "", "mfa", true, "MFA code accepted; session issued")
	raw, session, err := d.Sessions.CreateSession(c.userID, r.RemoteAddr, r.UserAgent())
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "creating the session failed")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Session-Token", raw)
	writeV2JSON(w, http.StatusOK, sessionBody(c.userID, "authenticated", "",
		session.ExpiresAt.UTC().Format(time.RFC3339),
		middleware.GenerateCSRFToken(d.CSRFKey, session.ID)))
}

func MfaConfirm(w http.ResponseWriter, r *http.Request) { mfaCode(w, r, true) }
func MfaVerify(w http.ResponseWriter, r *http.Request)  { mfaCode(w, r, false) }

// Reauth handles POST /api/v2/auth/reauth: a password plus a current MFA code
// on an already authenticated session.
func Reauth(w http.ResponseWriter, r *http.Request) {
	d := currentAuthDeps()
	userID := rbac.GetUserID(r.Context())
	sessionID := rbac.GetSessionID(r.Context())
	if userID == "" || sessionID == "" || d.DB == nil || d.Sessions == nil || d.TOTP == nil {
		writeV2Error(w, http.StatusForbidden, "a browser session is required")
		return
	}
	var body struct {
		Password string `json:"password"`
		Code     string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a JSON body is required")
		return
	}
	var hash string
	if err := d.DB.QueryRow(`SELECT password_hash FROM users WHERE id = ?`, userID).
		Scan(&hash); err != nil {
		writeV2Error(w, http.StatusUnauthorized, "invalid credentials")
		return
	}
	ok, err := auth.VerifyPassword(hash, body.Password)
	if err != nil || !ok {
		writeV2Error(w, http.StatusUnauthorized, "invalid credentials")
		return
	}
	secret, err := d.TOTP.GetTOTPSecret(userID)
	if err != nil || secret == "" || !auth.VerifyTOTP(secret, body.Code) {
		writeV2Error(w, http.StatusUnauthorized, "invalid MFA code")
		return
	}
	if err := RecordRecentMFA(d.DB, sessionID, userID, 5*time.Minute); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "recording the MFA proof failed")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeV2JSON(w, http.StatusOK, map[string]any{
		"requestId": uuid.New().String(), "status": "completed",
	})
}

// Logout handles POST /api/v2/auth/logout: it deletes only the caller's
// session, so one operator cannot terminate another's work.
func Logout(w http.ResponseWriter, r *http.Request) {
	d := currentAuthDeps()
	sessionID := rbac.GetSessionID(r.Context())
	if sessionID == "" || d.Sessions == nil {
		writeV2Error(w, http.StatusForbidden, "a browser session is required")
		return
	}
	if err := d.Sessions.DeleteSession(sessionID); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "ending the session failed")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeV2JSON(w, http.StatusOK, map[string]any{
		"requestId": uuid.New().String(), "status": "completed",
	})
}
