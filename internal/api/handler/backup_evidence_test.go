package handler

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestHostEvidenceDoesNotPromoteAcceptanceToConfirmation(t *testing.T) {
	db := newControlPlaneTestDB(t)
	defer db.Close()
	ctx := t.Context()
	pending, err := hostChecks(ctx, db, "user", false, false)
	if err != nil || len(pending) != 6 {
		t.Fatal(pending, err)
	}
	for _, check := range pending {
		if len(check.Missing) < 2 || check.Last != nil {
			t.Fatal(check)
		}
	}
	const insert = "INSERT INTO control_operations(scope,request_key,digest,status,response) VALUES(?,?,'irrelevant',?,?)"
	for _, tc := range []struct {
		path, key string
		http      int
		raw, want string
	}{
		{"cluster/pair-prepare", "secret-1", 200, `{"blocked":true,"parameters":"secret"}`, "blocked"},
		{"cluster/takeover-execute", "secret-2", 0, "", "unknown"},
		{"cluster/recovery-execute", "secret-3", 202, `{"status":"succeeded"}`, "accepted"},
		{"system/restore-execute", "secret-4", 503, `"secret"`, "unknown"},
		{"system/upgrade-execute", "secret-5", 409, `"secret"`, "blocked"},
		{"system/notification-test", "secret-6", 202, `{"id":"213a2963-f430-4408-b297-2766c2134e68","requestId":"secret-6","status":"succeeded","commitState":"committed"}`, "confirmed"},
	} {
		if _, err = db.Exec(insert, "scope:"+tc.path, tc.key, tc.http, []byte(tc.raw)); err != nil {
			t.Fatal(err)
		}
		last, err := latestAttempt(ctx, db, strings.Split(tc.path, "-")[0])
		if err != nil || last == nil || last.Reference == "" || last.Status != tc.want {
			t.Fatalf("%s: %+v %v", tc.path, last, err)
		}
		data, _ := json.Marshal(last)
		if strings.Contains(string(data), "secret") {
			t.Fatal("raw control data leaked")
		}
	}
}
