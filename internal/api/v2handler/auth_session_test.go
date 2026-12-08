package v2handler_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/v2handler"
	"github.com/jincaiw/GoDDI/internal/auth"
	"github.com/jincaiw/GoDDI/internal/rbac"
)

// An API token has no browser session. Reporting a session for it would be a
// fiction, so the request is refused.
func TestAuthSessionRefusesATokenWithoutASession(t *testing.T) {
	v2handler.SetSessionDeps([]byte("0123456789abcdef"), nil)
	t.Cleanup(func() { v2handler.SetSessionDeps(nil, nil) })

	rec := httptest.NewRecorder()
	v2handler.GetAuthSession(rec, httptest.NewRequest(http.MethodGet, "/api/v2/auth/session", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
	dumpProblem(t, "getAuthSession-403", rec)
}

func TestAuthSessionReturnsTheAuthenticatedState(t *testing.T) {
	db := newControlServices(t)
	userID, sessionID := uuid.New().String(), uuid.New().String()
	if _, err := db.Exec(`INSERT INTO users (id, username, password_hash) VALUES (?, 'alice', 'h')`, userID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO sessions (id, user_id, token_hash, expires_at)
		VALUES (?, ?, 'th', ?)`, sessionID, userID,
		time.Now().UTC().Add(time.Hour).Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	sm := auth.NewSessionManager(db)
	v2handler.SetSessionDeps([]byte("0123456789abcdef"), sm)
	t.Cleanup(func() { v2handler.SetSessionDeps(nil, nil) })

	r := httptest.NewRequest(http.MethodGet, "/api/v2/auth/session", nil)
	ctx := rbac.WithUserID(r.Context(), userID)
	ctx = rbac.WithSessionID(ctx, sessionID)
	r = r.WithContext(ctx)
	rec := httptest.NewRecorder()
	v2handler.GetAuthSession(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}

	dumpResponse(t, "getAuthSession", rec.Body.Bytes())
	for _, k := range []string{"userId", "state", "mfaRequired", "challengeId", "expiresAt", "csrfToken"} {
		if _, ok := body[k]; !ok {
			t.Fatalf("session is missing %q: %v", k, body)
		}
	}
	if len(body) != 6 {
		t.Fatalf("session has %d properties, want 6: %v", len(body), body)
	}
	if body["state"] != "authenticated" || body["mfaRequired"] != false || body["challengeId"] != nil {
		t.Fatalf("session = %v", body)
	}
	if body["userId"] != userID {
		t.Fatalf("userId = %v", body["userId"])
	}
	csrf, _ := body["csrfToken"].(string)
	if len(csrf) < 16 {
		t.Fatalf("csrfToken = %q", csrf)
	}
}
