package v2handler_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/v2handler"
)

func TestDeleteSecurityTokenRevokesIt(t *testing.T) {
	db := newControlServices(t)
	setSystemDB(t, db)
	id := uuid.New().String()
	uid := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO users (id, username, password_hash) VALUES (?, 'u', 'h')`, uid); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO api_tokens (id, user_id, name, token_hash, token_prefix, enabled)
		VALUES (?, ?, 't', ?, 'godd_', 1)`, id, uid, "h"); err != nil {
		t.Fatal(err)
	}

	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/security/tokens/{id}": v2handler.DeleteSecurityToken,
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, chiReq("/api/v2/security/tokens/"+id))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q", got)
	}
	var enabled int
	if err := db.QueryRow(`SELECT enabled FROM api_tokens WHERE id = ?`, id).Scan(&enabled); err != nil {
		t.Fatal(err)
	}
	if enabled != 0 {
		t.Fatal("the token is still enabled after revocation")
	}
}

// A nonexistent id is a 404, not a silent success: the operator must learn
// that nothing was revoked.
func TestDeleteSecurityTokenNotFound(t *testing.T) {
	db := newControlServices(t)
	setSystemDB(t, db)
	h := chiRouter(map[string]http.HandlerFunc{
		"/api/v2/security/tokens/{id}": v2handler.DeleteSecurityToken,
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, chiReq("/api/v2/security/tokens/"+uuid.New().String()))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	dumpProblem(t, "deleteSecurityTokensId-404", rec)
}
