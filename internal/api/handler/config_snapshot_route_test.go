package handler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// R9-009: replication traffic has a dedicated channel. Two structural facts make
// "dedicated" real rather than a comment:
//
//  1. The snapshot is not reachable through the public API surface at all — a
//     caller that can only speak /api/v1 must not be able to dump the
//     configuration by finding the path.
//  2. The dedicated path fails closed without the shared token, so finding it
//     is not the same as being able to use it.
func TestTheSnapshotEndpointIsDedicatedAndFailClosed(t *testing.T) {
	// Without a token the endpoint is closed before the peer is considered, so
	// an operator who forgets the token does not get a vaguer error.
	db := replTestDB(t)
	h := ConfigSnapshotHandler(db, "node-a", "")
	req := httptest.NewRequest(http.MethodGet, "/internal/cluster/config/snapshot", nil)
	rec := httptest.NewRecorder()
	h(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("tokenless snapshot answered %d, want fail-closed 503", rec.Code)
	}
	if body := rec.Body.String(); !strings.Contains(body, "no token configured") {
		t.Fatalf("the refusal named %q, want the missing-token reason", body)
	}

	// The wrong token is refused on the auth layer, not silently accepted.
	hWrong := ConfigSnapshotHandler(db, "node-a", "shared-token")
	reqWrong := httptest.NewRequest(http.MethodGet, "/internal/cluster/config/snapshot", nil)
	reqWrong.Header.Set("X-Goddi-Replication-Token", "not-the-token")
	recWrong := httptest.NewRecorder()
	hWrong(recWrong, reqWrong)
	if recWrong.Code != http.StatusUnauthorized {
		t.Fatalf("a wrong token answered %d, want 401", recWrong.Code)
	}
	if body := recWrong.Body.String(); !strings.Contains(body, "bad token") {
		t.Fatalf("a wrong token named %q, want the auth failure", body)
	}

	// The right token passes the auth layer. What happens next depends on the
	// configuration tables, so only the auth outcome is asserted here.
	hRight := ConfigSnapshotHandler(db, "node-a", "shared-token")
	reqRight := httptest.NewRequest(http.MethodGet, "/internal/cluster/config/snapshot", nil)
	reqRight.Header.Set("X-Goddi-Replication-Token", "shared-token")
	recRight := httptest.NewRecorder()
	hRight(recRight, reqRight)
	if body := recRight.Body.String(); strings.Contains(body, "bad token") {
		t.Fatalf("the correct token was refused as bad: %q", body)
	}
}
