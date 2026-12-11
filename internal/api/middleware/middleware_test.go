package middleware

import (
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jincaiw/GoDDI/internal/auth"
	"github.com/jincaiw/GoDDI/internal/config"
	"github.com/jincaiw/GoDDI/internal/rbac"
	_ "modernc.org/sqlite"
)

// deriveTestCSRFKey reproduces the HKDF-SHA256 derivation used by the
// middleware so tests can mint tokens the server will accept.
func deriveTestCSRFKey(jwtSecret string) []byte {
	key, err := hkdf.Key(sha256.New, []byte(jwtSecret), []byte("goddi-csrf-v1"), "csrf-auth", 32)
	if err != nil {
		sum := sha256.Sum256([]byte(jwtSecret + "goddi-csrf-v1"))
		return sum[:]
	}
	return key
}

func setupAPITokenAuthTest(t *testing.T, readonly bool, scope ...string) (http.Handler, string, *sql.DB) {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`
		CREATE TABLE users (id TEXT PRIMARY KEY, username TEXT NOT NULL, enabled BOOLEAN NOT NULL, must_change_password BOOLEAN DEFAULT FALSE);
		CREATE TABLE permissions (id TEXT PRIMARY KEY, resource TEXT NOT NULL, action TEXT NOT NULL, description TEXT, UNIQUE(resource, action));
		CREATE TABLE roles (id TEXT PRIMARY KEY, name TEXT NOT NULL UNIQUE, description TEXT, is_builtin BOOLEAN NOT NULL DEFAULT 0, created_at DATETIME NOT NULL, updated_at DATETIME NOT NULL);
		CREATE TABLE role_permissions (role_id TEXT NOT NULL, permission_id TEXT NOT NULL, created_at DATETIME NOT NULL, PRIMARY KEY (role_id, permission_id));
		CREATE TABLE user_roles (user_id TEXT NOT NULL, role_id TEXT NOT NULL, created_at DATETIME NOT NULL, PRIMARY KEY (user_id, role_id));
		CREATE TABLE api_tokens (
			id TEXT PRIMARY KEY, user_id TEXT NOT NULL, name TEXT NOT NULL,
			token_hash TEXT NOT NULL UNIQUE, token_prefix TEXT NOT NULL,
			description TEXT, scope TEXT, is_single_use BOOLEAN DEFAULT FALSE,
			is_readonly BOOLEAN DEFAULT FALSE, expires_at DATETIME,
			last_used_at DATETIME, last_used_ip TEXT, enabled BOOLEAN DEFAULT TRUE,
			created_at DATETIME NOT NULL, updated_at DATETIME NOT NULL
		);
		CREATE TABLE token_ip_restrictions (
			id TEXT PRIMARY KEY, token_id TEXT NOT NULL, cidr TEXT NOT NULL,
			created_at DATETIME NOT NULL
		);
		INSERT INTO users (id, username, enabled) VALUES ('user-1', 'api-user', 1);
		INSERT INTO permissions (id, resource, action, description) VALUES ('perm-dns-write', 'dns', 'write', 'dns write');
		INSERT INTO roles (id, name, description, is_builtin, created_at, updated_at) VALUES ('role-admin', 'admin', 'admin', 1, datetime('now'), datetime('now'));
		INSERT INTO role_permissions (role_id, permission_id, created_at) VALUES ('role-admin', 'perm-dns-write', datetime('now'));
		INSERT INTO user_roles (user_id, role_id, created_at) VALUES ('user-1', 'role-admin', datetime('now'));
	`)
	if err != nil {
		t.Fatal(err)
	}
	tokenMgr := auth.NewTokenManager(db)
	tokenScope := ""
	if len(scope) > 0 {
		tokenScope = scope[0]
	}
	_, fullToken, err := tokenMgr.CreateToken("user-1", "test", tokenScope, auth.TokenOptions{IsReadonly: readonly})
	if err != nil {
		t.Fatal(err)
	}
	jwtMgr, err := auth.NewJWTManager("test-secret-key-for-api-token-auth")
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Security: config.SecurityConfig{JWTSecret: "test-secret-key-for-api-token-auth"}}
	rbacMgr := rbac.NewRBACManager(db)
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handler := Authentication(jwtMgr, nil, tokenMgr, db)(CSRFProtection(cfg)(rbac.RequirePermission(rbacMgr, "dns", "write")(next)))
	return handler, fullToken, db
}

func TestAuthentication_APITokenAllowsPermissionAndSkipsCSRFForWrite(t *testing.T) {
	handler, token, db := setupAPITokenAuthTest(t, false)
	defer db.Close()

	for _, method := range []string{http.MethodGet, http.MethodPost} {
		req := httptest.NewRequest(method, "/api/v1/test", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s with API token returned %d, want 200", method, rec.Code)
		}
	}
}

func TestAuthentication_ReadonlyAPITokenRejectsMutation(t *testing.T) {
	handler, token, db := setupAPITokenAuthTest(t, true)
	defer db.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/test", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("readonly API token returned %d, want 403", rec.Code)
	}
}

func TestAuthentication_APITokenScopeRestrictsPermissions(t *testing.T) {
	handler, token, db := setupAPITokenAuthTest(t, false, "dns:read")
	defer db.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/test", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("scoped API token returned %d, want 403", rec.Code)
	}
}

func TestAuthentication_APITokenScopeAllowsMatchingPermission(t *testing.T) {
	handler, token, db := setupAPITokenAuthTest(t, false, "dns:write")
	defer db.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/test", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("matching-scope API token returned %d, want 200", rec.Code)
	}
}

// --- CORS Tests ---

func TestCORS_NonWhitelistedOrigin(t *testing.T) {
	cfg := &config.Config{
		Server: config.ServerConfig{
			PublicURL: "http://localhost:8080",
		},
	}

	handler := CORS(cfg)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest("GET", "/api/v1/test", nil)
	req.Header.Set("Origin", "http://evil.example.com")
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	// Non-whitelisted origin should NOT get CORS headers
	if v := rec.Header().Get("Access-Control-Allow-Origin"); v != "" {
		t.Errorf("Access-Control-Allow-Origin = %q, want empty for non-whitelisted origin", v)
	}
	if v := rec.Header().Get("Access-Control-Expose-Headers"); v != "" {
		t.Errorf("Access-Control-Expose-Headers = %q, want empty for non-whitelisted origin", v)
	}
}

func TestCORS_WhitelistedOrigin(t *testing.T) {
	cfg := &config.Config{
		Server: config.ServerConfig{
			PublicURL: "http://localhost:8080",
		},
	}

	handler := CORS(cfg)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest("GET", "/api/v1/test", nil)
	req.Header.Set("Origin", "http://localhost:8080")
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	// Whitelisted origin should get CORS headers
	if v := rec.Header().Get("Access-Control-Allow-Origin"); v != "http://localhost:8080" {
		t.Errorf("Access-Control-Allow-Origin = %q, want %q", v, "http://localhost:8080")
	}
	if v := rec.Header().Get("Access-Control-Allow-Methods"); v == "" {
		t.Error("Access-Control-Allow-Methods should be set")
	}
	if v := rec.Header().Get("Access-Control-Allow-Credentials"); v != "true" {
		t.Errorf("Access-Control-Allow-Credentials = %q, want %q", v, "true")
	}
	exposed := strings.Split(strings.ToLower(rec.Header().Get("Access-Control-Expose-Headers")), ",")
	for _, want := range []string{"etag", "location", "x-request-id"} {
		found := false
		for _, value := range exposed {
			if strings.TrimSpace(value) == want {
				found = true
			}
		}
		if !found {
			t.Errorf("missing exposed header %q in %v", want, exposed)
		}
	}
}

func TestCORS_ConfiguredOriginRequiresExactSchemeHostAndEffectivePort(t *testing.T) {
	t.Setenv("GODDI_ENV", "production")
	cfg := &config.Config{
		Server: config.ServerConfig{
			PublicURL: "https://admin.example.test:8443",
		},
	}
	handler := CORS(cfg)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	tests := []struct {
		origin string
		want   bool
	}{
		{origin: "https://admin.example.test:8443", want: true},
		{origin: "https://admin.example.test", want: false},
		{origin: "http://admin.example.test:8443", want: false},
		{origin: "https://other.example.test:8443", want: false},
		{origin: "https://admin.example.test:0", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.origin, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/test", nil)
			req.Header.Set("Origin", tt.origin)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			got := rec.Header().Get("Access-Control-Allow-Origin") != ""
			if got != tt.want {
				t.Errorf("origin %q allowed = %t, want %t", tt.origin, got, tt.want)
			}
		})
	}
}

func TestCORS_DefaultPortsMatchExplicitAndImplicitForms(t *testing.T) {
	t.Setenv("GODDI_ENV", "production")
	cfg := &config.Config{
		Server: config.ServerConfig{
			PublicURL: "https://admin.example.test",
		},
	}
	handler := CORS(cfg)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	for _, origin := range []string{"https://admin.example.test", "https://admin.example.test:443"} {
		t.Run(origin, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/test", nil)
			req.Header.Set("Origin", origin)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if got := rec.Header().Get("Access-Control-Allow-Origin"); got == "" {
				t.Errorf("origin %q should match the HTTPS default port", origin)
			}
		})
	}
}

func TestCORS_LocalhostDevMode(t *testing.T) {
	cfg := &config.Config{
		Server: config.ServerConfig{
			PublicURL: "http://localhost:8080",
		},
	}

	handler := CORS(cfg)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// Any loopback port should be allowed in dev mode, but a scheme mismatch
	// remains rejected.
	tests := []struct {
		origin string
		want   bool
	}{
		{origin: "http://localhost:3000", want: true},
		{origin: "http://localhost:5173", want: true},
		{origin: "http://127.0.0.1:3000", want: true},
		{origin: "http://[::1]:3000", want: true},
		{origin: "https://localhost:3000", want: true},
		{origin: "ftp://localhost:3000", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.origin, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/api/v1/test", nil)
			req.Header.Set("Origin", tt.origin)
			rec := httptest.NewRecorder()

			handler.ServeHTTP(rec, req)

			got := rec.Header().Get("Access-Control-Allow-Origin") != ""
			if got != tt.want {
				t.Errorf("origin %q allowed = %t, want %t", tt.origin, got, tt.want)
			}
		})
	}
}

func TestCORS_PreflightOptions(t *testing.T) {
	cfg := &config.Config{
		Server: config.ServerConfig{
			PublicURL: "http://localhost:8080",
		},
	}

	handler := CORS(cfg)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("next handler should not be called for OPTIONS")
	}))

	req := httptest.NewRequest("OPTIONS", "/api/v1/test", nil)
	req.Header.Set("Origin", "http://localhost:8080")
	req.Header.Set("Access-Control-Request-Method", "POST")
	req.Header.Set("Access-Control-Request-Headers", "content-type, authorization, idempotency-key, if-match")
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Errorf("OPTIONS response status = %d, want %d", rec.Code, http.StatusNoContent)
	}
	allowed := strings.ToLower(rec.Header().Get("Access-Control-Allow-Headers"))
	for _, name := range []string{"content-type", "authorization", "idempotency-key", "if-match"} {
		found := false
		for _, value := range strings.Split(allowed, ",") {
			if strings.TrimSpace(value) == name {
				found = true
			}
		}
		if !found {
			t.Errorf("missing CORS header %q in %q", name, allowed)
		}
	}
	denied := httptest.NewRequest("OPTIONS", "/api/v1/test", nil)
	denied.Header.Set("Origin", "https://evil.example.com")
	denied.Header.Set("Access-Control-Request-Method", "POST")
	denied.Header.Set("Access-Control-Request-Headers", "idempotency-key, if-match")
	deniedRec := httptest.NewRecorder()
	handler.ServeHTTP(deniedRec, denied)
	if deniedRec.Code != http.StatusNoContent || deniedRec.Header().Get("Access-Control-Allow-Origin") != "" || deniedRec.Header().Get("Access-Control-Allow-Headers") != "" {
		t.Errorf("unexpected CORS grant to unauthorized origin: status=%d headers=%v", deniedRec.Code, deniedRec.Header())
	}
}

// --- CSRF Tests ---

func TestCSRF_ValidToken(t *testing.T) {
	cfg := &config.Config{
		Security: config.SecurityConfig{
			JWTSecret: "test-secret-key-for-csrf-testing",
		},
	}

	csrfKey := deriveTestCSRFKey(cfg.Security.JWTSecret)

	// Generate a valid CSRF token (no session claim -> empty binding)
	token := GenerateCSRFToken(csrfKey, "")

	handler := CSRFProtection(cfg)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest("POST", "/api/v1/test", nil)
	req.Header.Set("X-CSRF-Token", token)
	req.Header.Set("Cookie", "session=abc123")
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("Valid CSRF token: status = %d, want %d", rec.Code, http.StatusOK)
	}
}

func TestCSRF_SessionBound(t *testing.T) {
	cfg := &config.Config{
		Security: config.SecurityConfig{
			JWTSecret: "test-secret-key-for-csrf-testing",
		},
	}

	csrfKey := deriveTestCSRFKey(cfg.Security.JWTSecret)

	handler := CSRFProtection(cfg)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// A token minted for session A must be accepted only when the request
	// context carries session A.
	tokenA := GenerateCSRFToken(csrfKey, "session-a")

	req := httptest.NewRequest("POST", "/api/v1/test", nil)
	req.Header.Set("X-CSRF-Token", tokenA)
	ctx := rbac.WithSessionID(req.Context(), "session-a")
	req = req.WithContext(ctx)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("Session-bound CSRF token for matching session: status = %d, want %d", rec.Code, http.StatusOK)
	}

	// Same token replayed under session B must be rejected.
	req = httptest.NewRequest("POST", "/api/v1/test", nil)
	req.Header.Set("X-CSRF-Token", tokenA)
	ctx = rbac.WithSessionID(req.Context(), "session-b")
	req = req.WithContext(ctx)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("Session-bound CSRF token replayed under another session: status = %d, want %d", rec.Code, http.StatusUnauthorized)
	}
}

func TestCSRF_InvalidToken(t *testing.T) {
	cfg := &config.Config{
		Security: config.SecurityConfig{
			JWTSecret: "test-secret-key-for-csrf-testing",
		},
	}

	handler := CSRFProtection(cfg)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("next handler should not be called with invalid CSRF token")
	}))

	req := httptest.NewRequest("POST", "/api/v1/test", nil)
	req.Header.Set("X-CSRF-Token", "invalid-token-value")
	req.Header.Set("Cookie", "session=abc123")
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Errorf("Invalid CSRF token: status = %d, want %d", rec.Code, http.StatusUnauthorized)
	}
}

func TestCSRF_ExpiredToken(t *testing.T) {
	cfg := &config.Config{
		Security: config.SecurityConfig{
			JWTSecret: "test-secret-key-for-csrf-testing",
		},
	}

	csrfKey := deriveTestCSRFKey(cfg.Security.JWTSecret)

	// Generate an expired token (timestamp 25 hours ago)
	expiredTimestamp := strconv.FormatInt(time.Now().Unix()-90000, 10)
	mac := hmac.New(sha256.New, csrfKey)
	mac.Write([]byte(expiredTimestamp))
	signature := hex.EncodeToString(mac.Sum(nil))
	expiredToken := expiredTimestamp + ":" + signature

	handler := CSRFProtection(cfg)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("next handler should not be called with expired CSRF token")
	}))

	req := httptest.NewRequest("POST", "/api/v1/test", nil)
	req.Header.Set("X-CSRF-Token", expiredToken)
	req.Header.Set("Cookie", "session=abc123")
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Errorf("Expired CSRF token: status = %d, want %d", rec.Code, http.StatusUnauthorized)
	}
}

func TestCSRF_BearerTokenDoesNotSkipCSRF(t *testing.T) {
	cfg := &config.Config{
		Security: config.SecurityConfig{
			JWTSecret: "test-secret-key-for-csrf-testing",
		},
	}

	handler := CSRFProtection(cfg)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("next handler should not be called without a valid CSRF token, even with a Bearer header")
	}))

	req := httptest.NewRequest("POST", "/api/v1/test", nil)
	req.Header.Set("Authorization", "Bearer eyJhbGciOiJIUzI1NiJ9.test")
	// No CSRF token; the Bearer header must not bypass CSRF.
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Errorf("Bearer token should NOT skip CSRF: status = %d, want %d", rec.Code, http.StatusUnauthorized)
	}
}

func TestCSRF_SafeMethodsSkipCSRF(t *testing.T) {
	cfg := &config.Config{
		Security: config.SecurityConfig{
			JWTSecret: "test-secret-key-for-csrf-testing",
		},
	}

	handler := CSRFProtection(cfg)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	for _, method := range []string{"GET", "HEAD", "OPTIONS"} {
		t.Run(method, func(t *testing.T) {
			req := httptest.NewRequest(method, "/api/v1/test", nil)
			// No CSRF token, but safe method should skip CSRF
			rec := httptest.NewRecorder()

			handler.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Errorf("Safe method %s should skip CSRF: status = %d, want %d", method, rec.Code, http.StatusOK)
			}
		})
	}
}

// A user who must change their password is confined to the account-security
// paths on the session branch. An API token must not be a way around that: a
// token issued before the confinement would otherwise keep mutating
// configuration for exactly the account that is mid-recovery.
func TestAnAPITokenCannotBypassTheMustChangePasswordConfinement(t *testing.T) {
	handler, token, db := setupAPITokenAuthTest(t, false)
	defer db.Close()

	// Mark the token's owner as owing a password change.
	if _, err := db.Exec(`UPDATE users SET must_change_password = 1 WHERE id = 'user-1'`); err != nil {
		t.Fatal(err)
	}

	// A normal API path is refused.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/test", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code == http.StatusOK {
		t.Fatal("an API token from a must-change user reached a normal API path")
	}

	// An account-security path is allowed, so the user can actually change the
	// password the token is blocked on.
	req2 := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	req2.Header.Set("Authorization", "Bearer "+token)
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("an account-security path returned %d for a must-change API token, want 200", rec2.Code)
	}
}
