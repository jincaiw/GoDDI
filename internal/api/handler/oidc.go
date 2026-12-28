package handler

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/jincaiw/GoDDI/internal/api/middleware"
	"github.com/jincaiw/GoDDI/internal/api/response"
	"github.com/jincaiw/GoDDI/internal/auth"
)

const flowCookie = "__Host-GoDDI-oidc-flow"
const finishCookie = "__Host-GoDDI-oidc-finish"

// The bootstrap administrator is local-only. A dedicated SSO account is
// not allowed to fall back to password login when the issuer is unavailable.
func (h *Handlers) LocalAllowed(user, name string) bool {
	return strings.EqualFold(name, "admin") || !h.OIDC.Bound(user)
}

func cookieValue(r *http.Request, name string) string {
	c, err := r.Cookie(name)
	if err != nil {
		return ""
	}
	return c.Value
}
func setFlowCookie(w http.ResponseWriter, name, value string, ttl int) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Secure: true, HttpOnly: true, Path: "/", SameSite: http.SameSiteLaxMode, MaxAge: ttl})
}
func (h *Handlers) ssoEvent(r *http.Request, id, name string, ok bool, reason string) error {
	return h.auditMgr.LogLogin(id, name, "oidc", getClientIP(r), r.UserAgent(), ok, reason)
}

func (h *Handlers) SSOAvailability(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	response.OK(w, map[string]bool{"enabled": h.OIDC != nil})
}

func (h *Handlers) BeginSSO(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if h.OIDC == nil {
		response.ServiceUnavailable(w, "SSO unavailable", nil)
		return
	}
	key, target, err := h.OIDC.Begin(r.Context())
	if err != nil {
		logAuditError("oidc", h.ssoEvent(r, "", "", false, "issuer unavailable"))
		http.Redirect(w, r, "/login?oidc=failed", http.StatusSeeOther)
		return
	}
	setFlowCookie(w, flowCookie, key, 300)
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func (h *Handlers) SSOCallback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if h.OIDC == nil {
		response.ServiceUnavailable(w, "SSO unavailable", nil)
		return
	}
	setFlowCookie(w, flowCookie, "", -1)
	setFlowCookie(w, finishCookie, "", -1)
	denied := func() {
		logAuditError("oidc", h.ssoEvent(r, "", "", false, "authorization response rejected"))
		http.Redirect(w, r, "/login?oidc=failed", http.StatusSeeOther)
	}
	q := r.URL.Query()
	if len(q["code"]) != 1 || len(q["state"]) != 1 || q.Has("error") {
		denied()
		return
	}
	id, err := h.OIDC.Exchange(r.Context(), cookieValue(r, flowCookie), q.Get("state"), q.Get("code"))
	if err != nil {
		denied()
		return
	}
	totp, err := h.totpMgr.IsTOTPEnabled(id.User())
	if err != nil {
		denied()
		return
	}
	key, err := h.OIDC.Ticket(id)
	if err != nil {
		denied()
		return
	}
	setFlowCookie(w, finishCookie, key, 60)
	step := "finish"
	if totp {
		step = "otp"
	}
	http.Redirect(w, r, "/login?oidc="+step, http.StatusSeeOther)
}

func (h *Handlers) CompleteSSO(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if h.OIDC == nil {
		response.ServiceUnavailable(w, "SSO unavailable", nil)
		return
	}
	if !h.OIDC.SameOrigin(r.Header.Get("Origin")) {
		response.Forbidden(w, "Same-origin sign-in required")
		return
	}
	setFlowCookie(w, finishCookie, "", -1)
	var in struct {
		Code string `json:"totp_code"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	dec.DisallowUnknownFields()
	if dec.Decode(&in) != nil || dec.Decode(new(any)) != io.EOF {
		response.BadRequest(w, "Invalid sign-in")
		return
	}
	id, err := h.OIDC.Consume(cookieValue(r, finishCookie))
	user := id.User()
	var name string
	var enabled, change bool
	denied := func() {
		logAuditError("oidc", h.ssoEvent(r, user, name, false, "identity, account or group check failed"))
		response.Unauthorized(w, "Sign-in denied. Start a new sign-in.")
	}
	if err != nil || h.db.QueryRowContext(r.Context(), "SELECT username,enabled,must_change_password FROM users WHERE id=?", user).Scan(&name, &enabled, &change) != nil || !enabled || change || h.LocalAllowed(user, name) {
		denied()
		return
	}
	ip := getClientIP(r)
	allowed, err := h.rateLimit.CheckLoginRate(name, ip)
	if err != nil || !allowed {
		denied()
		return
	}
	ceiling, err := h.OIDC.Verify(r.Context(), id)
	if err != nil {
		denied()
		return
	}
	a, err := h.rbacMgr.Resolve(r.Context(), user, ceiling, nil)
	if err != nil || len(a.Roles) == 0 {
		denied()
		return
	}
	totp, err := h.totpMgr.IsTOTPEnabled(user)
	if err != nil {
		denied()
		return
	}
	if totp {
		secret, err := h.totpMgr.GetTOTPSecret(user)
		if err != nil || !auth.VerifyTOTP(secret, in.Code) {
			_ = h.rateLimit.RecordFailedLogin(name, ip)
			denied()
			return
		}
	}
	_, sess, err := h.sessMgr.CreateSessionUntil(user, ip, r.UserAgent(), id.Expires())
	if err != nil {
		denied()
		return
	}
	committed := false
	defer func() {
		if !committed {
			_ = h.sessMgr.DeleteSession(sess.ID)
			h.OIDC.Forget(sess.ID)
		}
	}()
	if !sess.UserEnabled || sess.MustChangePassword || h.OIDC.Attach(sess.ID, id) != nil {
		denied()
		return
	}
	token, err := h.jwtMgr.GenerateFederatedToken(user, name, a.RoleIDs(), sess.ID, id.Expires())
	if err != nil {
		denied()
		return
	}
	if _, err = h.db.ExecContext(r.Context(), "UPDATE users SET last_login_at=datetime('now') WHERE id=?", user); err != nil {
		denied()
		return
	}
	if err = h.ssoEvent(r, user, name, true, "verified identity and live group membership"); err != nil {
		response.ServiceUnavailable(w, "Sign-in audit unavailable", nil)
		return
	}
	committed = true
	response.OK(w, map[string]any{"token": token, "csrf_token": middleware.GenerateCSRFToken(h.jwtMgr.CSRFKey(), sess.ID), "user_id": user, "username": name, "totp_enabled": totp, "expires_in": int(time.Until(id.Expires()).Seconds())})
}
