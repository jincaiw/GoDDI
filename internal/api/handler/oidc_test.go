package handler

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-jose/go-jose/v4"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"golang.org/x/oauth2"

	"github.com/jincaiw/GoDDI/internal/api/middleware"
	"github.com/jincaiw/GoDDI/internal/config"
	"github.com/jincaiw/GoDDI/internal/federation"
	"github.com/jincaiw/GoDDI/internal/rbac"
)

// Local TLS discovery, JWKS, token endpoint and live UserInfo. There is no
// hard-coded signing material, network authority, or unsigned login shortcut.
func TestFederatedLoginBindsBrowserAndLiveGroupMembership(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var nonce, challenge, mode string
	var forgetBeforeReply func()
	setMode := func(next string) { mu.Lock(); mode = next; mu.Unlock() }
	const clientID = "console"
	const sub = "external-subject"
	mux := http.NewServeMux()
	srv := httptest.NewTLSServer(mux)
	defer srv.Close()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"issuer": srv.URL, "authorization_endpoint": srv.URL + "/authorize", "token_endpoint": srv.URL + "/token", "jwks_uri": srv.URL + "/keys", "userinfo_endpoint": srv.URL + "/info", "id_token_signing_alg_values_supported": []string{"RS256"}})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "test", Use: "sig", Algorithm: "RS256"}}})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if challenge == "" || oauth2.S256ChallengeFromVerifier(r.FormValue("code_verifier")) != challenge || r.FormValue("code") != "valid" {
			w.WriteHeader(400)
			return
		}
		n := nonce
		if mode == "bad-nonce" {
			n += "invalid"
		}
		claims := jwt.MapClaims{"iss": srv.URL, "aud": clientID, "sub": sub, "nonce": n, "iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix()}
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
		tok.Header["kid"] = "test"
		raw, err := tok.SignedString(key)
		if err != nil {
			t.Error(err)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"expires_in": 900, "token_type": "Bearer", "access_token": "from-issuer", "id_token": raw})
	})
	mux.HandleFunc("/info", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer from-issuer" {
			w.WriteHeader(401)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		groups := []string{"net-read", "unmapped"}
		user := sub
		switch mode {
		case "revoked":
			groups = nil
		case "offline":
			w.WriteHeader(503)
			return
		case "other":
			user = "wrong"
		case "concurrent-logout":
			forgetBeforeReply()
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"sub": user, "groups": groups})
	})
	user, read, write := uuid.NewString(), uuid.NewString(), uuid.NewString()
	cfg := config.SSOConfig{Enabled: true, Provider: "oidc", Authority: srv.URL, RedirectURL: "https://console.test" + config.OIDCCallback, ClientID: clientID, ClientSecret: uuid.NewString(), Subjects: map[string]string{sub: user}, GroupMapping: fmt.Sprintf(`{"net-read":[%q],"net-write":[%q]}`, read, write)}
	db := newControlPlaneTestDB(t)
	defer db.Close()
	h := NewHandlers(db, uuid.NewString(), uuid.NewString(), 6, 60)
	h.OIDC, err = federation.New(cfg, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []struct {
		query string
		args  []any
	}{
		{"INSERT INTO users(id,username,password_hash) VALUES(?,'external','unused')", []any{user}},
		{"INSERT INTO roles(id,name) VALUES(?,'east-reader'),(?,'east-editor')", []any{read, write}},
		{"INSERT INTO user_roles(user_id,role_id) VALUES(?,?),(?,?)", []any{user, read, user, write}},
		{"INSERT OR IGNORE INTO permissions(id,resource,action) VALUES('rd','ipam','read'),('wr','ipam','write')", nil},
		{"INSERT INTO role_permissions(role_id,permission_id) SELECT ?,id FROM permissions WHERE resource='ipam' AND action='read'", []any{read}},
		{"INSERT INTO role_permissions(role_id,permission_id) SELECT ?,id FROM permissions WHERE resource='ipam' AND action='write'", []any{write}},
	} {
		if _, err := db.Exec(q.query, q.args...); err != nil {
			t.Fatal(err)
		}
	}
	if h.LocalAllowed(user, "external") || !h.LocalAllowed(user, "admin") || !h.LocalAllowed("emergency", "break-glass") {
		t.Fatal("local authentication policy")
	}
	cookie := func(w *httptest.ResponseRecorder, name string) *http.Cookie {
		t.Helper()
		for _, c := range w.Result().Cookies() {
			if c.Name == name && c.MaxAge > 0 && c.Secure && c.HttpOnly && c.Path == "/" && c.Domain == "" {
				return c
			}
		}
		t.Fatalf("missing secure cookie %s", name)
		return nil
	}
	begin := func() (*http.Cookie, string) {
		t.Helper()
		w := httptest.NewRecorder()
		h.BeginSSO(w, httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/start", nil))
		u, err := url.Parse(w.Header().Get("Location"))
		if err != nil || u.Path != "/authorize" {
			t.Fatalf("discovery failed: %v", err)
		}
		mu.Lock()
		nonce, challenge = u.Query().Get("nonce"), u.Query().Get("code_challenge")
		mu.Unlock()
		if u.Query().Get("code_challenge_method") != "S256" || u.Query().Get("state") == "" {
			t.Fatal("PKCE or state missing")
		}
		return cookie(w, flowCookie), u.Query().Get("state")
	}
	callback := func(c *http.Cookie, state string, ok bool) *http.Cookie {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, config.OIDCCallback+"?code=valid&state="+state, nil)
		r.AddCookie(c)
		w := httptest.NewRecorder()
		h.SSOCallback(w, r)
		if ok {
			if w.Header().Get("Location") != "/login?oidc=finish" {
				t.Fatalf("unexpected callback redirect %s", w.Header().Get("Location"))
			}
			return cookie(w, finishCookie)
		}
		if w.Header().Get("Location") != "/login?oidc=failed" {
			t.Fatal("invalid callback accepted")
		}
		return nil
	}
	finish := func(c *http.Cookie, expected int) string {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/api/v1/auth/oidc/complete", strings.NewReader("{}"))
		r.AddCookie(c)
		r.Header.Set("Origin", "https://console.test")
		w := httptest.NewRecorder()
		h.CompleteSSO(w, r)
		if w.Code != expected {
			t.Fatalf("complete=%d want %d", w.Code, expected)
		}
		if expected != 200 {
			return ""
		}
		var res struct {
			Data struct {
				Token string `json:"token"`
				CSRF  string `json:"csrf_token"`
			} `json:"data"`
		}
		if json.Unmarshal(w.Body.Bytes(), &res) != nil || res.Data.Token == "" || res.Data.CSRF == "" || strings.Contains(w.Body.String(), "from-issuer") {
			t.Fatal("invalid exchange")
		}
		return res.Data.Token
	}
	c, state := begin()
	callback(c, state+"mismatch", false)
	callback(c, state, false)
	setMode("bad-nonce")
	c, state = begin()
	callback(c, state, false)
	setMode("other")
	c, state = begin()
	finish(callback(c, state, true), 401)
	setMode("revoked")
	c, state = begin()
	finish(callback(c, state, true), 401)
	for _, reason := range []string{"revoked", "offline", "local-removal", "concurrent-logout"} {
		setMode("")
		c, state = begin()
		ticket := callback(c, state, true)
		callback(c, state, false)
		token := finish(ticket, 200)
		finish(ticket, 401)
		call := func(action string, want int) {
			t.Helper()
			r := httptest.NewRequest(http.MethodGet, "/api/v1/ipam/spaces", nil)
			r.Header.Set("Authorization", "Bearer "+token)
			w := httptest.NewRecorder()
			middleware.JWTAuth(h.jwtMgr, h.sessMgr)(h.CurrentAuthority(rbac.RequirePermission(h.rbacMgr, "ipam", action)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })))).ServeHTTP(w, r)
			if w.Code != want {
				t.Fatalf("%s got %d want %d", action, w.Code, want)
			}
		}
		call("read", 200)
		call("write", 403)
		r := httptest.NewRequest(http.MethodPost, "/api/v1/auth/refresh", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.RefreshToken(w, r)
		if w.Code != 401 {
			t.Fatal("local refresh of federated credential")
		}
		if reason == "local-removal" {
			if _, err := db.Exec("DELETE FROM user_roles WHERE user_id=? AND role_id=?", user, read); err != nil {
				t.Fatal(err)
			}
		} else if reason == "concurrent-logout" {
			claims, err := h.jwtMgr.ParseToken(token)
			if err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			mode = reason
			forgetBeforeReply = func() { h.OIDC.Forget(claims.SessionID) }
			mu.Unlock()
		} else {
			setMode(reason)
		}
		call("read", 401)
		setMode("")
		if reason == "local-removal" {
			if _, err := db.Exec("INSERT INTO user_roles(user_id,role_id) VALUES(?,?)", user, read); err != nil {
				t.Fatal(err)
			}
		}
		// An administrator restoring the grant must not revive a revoked token.
		call("read", 401)
	}
	var count int
	if err = db.QueryRow("SELECT count(*) FROM login_history WHERE auth_type='oidc' AND success=1").Scan(&count); err != nil || count != 4 {
		t.Fatal(count, err)
	}
	if err = db.QueryRow("SELECT count(*) FROM login_history WHERE auth_type='oidc' AND success=0 AND reason='local role grant revoked' AND user_id=?", user).Scan(&count); err != nil || count != 1 {
		t.Fatal("missing local revocation audit", count, err)
	}
}

func TestPreviewIntersectsGroupsWithLocalGrantsAndAudits(t *testing.T) {
	db := newControlPlaneTestDB(t)
	defer db.Close()
	user, read, write, other := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	h := NewHandlers(db, uuid.NewString(), uuid.NewString(), 6, 60)
	cfg := config.SSOConfig{Enabled: true, Provider: "oidc", Authority: "https://offline.test", RedirectURL: "https://console.test" + config.OIDCCallback, ClientID: "console", ClientSecret: uuid.NewString(), Subjects: map[string]string{"sub": user}, GroupMapping: fmt.Sprintf(`{"team":[%q],"edit":[%q],"not-assigned":[%q]}`, read, write, other)}
	var err error
	h.OIDC, err = federation.New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []struct {
		stmt string
		args []any
	}{
		{"INSERT INTO users(id,username,password_hash) VALUES(?,'member','unused'),('reviewer','reviewer','unused')", []any{user}},
		{"INSERT INTO roles(id,name) VALUES(?,'reader'),(?,'editor'),(?,'extra')", []any{read, write, other}},
		{"INSERT INTO user_roles(user_id,role_id) VALUES(?,?),(?,?)", []any{user, read, user, write}},
		{"INSERT OR IGNORE INTO permissions(id,resource,action) VALUES('rd','dns','read'),('wr','dns','write')", nil},
		{"INSERT INTO role_permissions(role_id,permission_id) SELECT ?,id FROM permissions WHERE resource='dns' AND action='read'", []any{read}},
		{"INSERT INTO role_permissions(role_id,permission_id) SELECT ?,id FROM permissions WHERE resource='dns' AND action='write'", []any{write}},
		{"INSERT INTO dns_zones(id,name,type,soa_mname,soa_rname,serial) VALUES('public','public.test.','primary','ns.','admin.',1),('hidden','secret.test.','primary','ns.','admin.',1)", nil},
		{"INSERT INTO dns_zone_permissions(id,zone_id,principal_type,principal_id,can_view,can_modify) VALUES('acl','hidden','group',?,1,1)", []any{read}},
	} {
		if _, err = db.Exec(q.stmt, q.args...); err != nil {
			t.Fatal(err)
		}
	}
	for i, c := range []struct {
		body   string
		n      int
		rd, wr bool
	}{
		{`{}`, 0, false, false},
		{`{"federated":true,"groups":["other","not-assigned"]}`, 0, false, false},
		{`{"federated":true,"groups":["team"]}`, 1, true, false},
		{`{"federated":true,"groups":["edit","team"]}`, 2, true, true},
		{`{"federated":true,"groups":["edit","team"]}`, 0, false, false},
	} {
		if i == 4 {
			if _, err = db.Exec("UPDATE users SET enabled=0 WHERE id=?", user); err != nil {
				t.Fatal(err)
			}
		}
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(c.body))
		rc := chi.NewRouteContext()
		rc.URLParams.Add("id", user)
		ctx := context.WithValue(req.Context(), chi.RouteCtxKey, rc)
		ctx = rbac.WithAccess(rbac.WithUserID(ctx, "reviewer"), &rbac.Access{Permissions: []rbac.Permission{{Resource: "dns", Action: "read"}}})
		rec := httptest.NewRecorder()
		h.PreviewAccess(rec, req.WithContext(ctx))
		var result struct {
			Data accessPreview `json:"data"`
		}
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &result) != nil {
			t.Fatal(rec.Code, rec.Body)
		}
		p := result.Data
		if !p.Bound || p.Local || len(p.Groups) != 3 || len(p.Roles) != c.n || len(p.Zones) != 1 || p.Zones[0].ID != "public" || p.Zones[0].Read != c.rd || p.Zones[0].Write != c.wr || len(p.Modules) != 3 || p.Modules[0].Read != c.rd || p.Modules[0].Write != c.wr {
			t.Fatal(i, p)
		}
	}
	var logs, grants int
	if err = db.QueryRow("SELECT count(*) FROM audit_logs WHERE action='access_preview' AND user_id='reviewer' AND resource_id=?", user).Scan(&logs); err != nil || logs != 5 {
		t.Fatal(logs, err)
	}
	if err = db.QueryRow("SELECT count(*) FROM user_roles WHERE user_id=?", user).Scan(&grants); err != nil || grants != 2 {
		t.Fatal(grants, err)
	}
}
