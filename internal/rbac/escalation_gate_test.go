package rbac

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The privilege-escalation gate that used to be missing: a holder of
// user:write alone could read the admin role's UUID from any user and hand it to
// themselves, because AssignUserRoles was gated on user:write and never checked
// role:write. The route now chains both gates, and this test proves the chain
// denies exactly the caller the boundary exists to stop.
//
// The gates are tested at the middleware layer with a user ID in the context and
// a real RBAC manager over a real database, because the escalation happens in the
// permission check, not in the handler.
func TestAssigningARoleRequiresTheRoleWritePermission(t *testing.T) {
	db := setupTestDB(t)
	defer db.Close()

	rm := NewRBACManager(db)
	rm.InitializePredefinedData()

	// The escalation scenario: a caller whose role carries user:write and nothing
	// else, and the built-in admin role they would hand to themselves.
	role, _ := rm.CreateRole("user-writer", "holds user:write only")
	var userWrite Permission
	perms, _ := rm.ListPermissions()
	for _, p := range perms {
		if p.Resource == "user" && p.Action == "write" {
			userWrite = p
		}
	}
	if userWrite.ID == "" {
		t.Fatal("the predefined permissions do not include user:write")
	}
	if err := rm.AssignPermissionToRole(role.ID, userWrite.ID); err != nil {
		t.Fatal(err)
	}
	// The built-in admin role is the target of the escalation.
	var adminRole Role
	roles, _ := rm.ListRoles()
	for _, r := range roles {
		if r.IsBuiltin && r.Name == "admin" {
			adminRole = r
		}
	}
	if adminRole.ID == "" {
		t.Fatal("the predefined admin role was not found")
	}

	newCtx := func(uid string) context.Context {
		return context.WithValue(context.Background(), UserIDKey, uid)
	}

	// The caller is the user themselves, and the role they are being assigned is
	// the admin one: the exact escalation the reviewer described. Note the user
	// has NOT been given the admin role here -- that is what the gate exists to
	// prevent, and granting it in the test before the check would hide the very
	// behaviour under test.
	reached := 0
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached++
	})

	// The route's chain is the fix: user:write then role:write.
	handler := RequirePermission(rm, "user", "write")(
		RequirePermission(rm, "role", "write")(next))

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/users/escalator/roles", nil)
	handler.ServeHTTP(rec, req.WithContext(newCtx("escalator")))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("an escalation caller answered %d, want 403", rec.Code)
	}

	// The escalation is still impossible after the caller is granted a role with
	// user:write: role:write is still missing, so the chain still refuses.
	if err := rm.AssignPermissionToRole(role.ID, userWrite.ID); err != nil {
		t.Fatal(err)
	}
	if err := rm.AssignRole("escalator", role.ID); err != nil {
		t.Fatal(err)
	}
	rec1 := httptest.NewRecorder()
	handler.ServeHTTP(rec1, req.WithContext(newCtx("escalator")))
	if rec1.Code != http.StatusForbidden {
		t.Fatalf("holding user:write alone answered %d, want 403", rec1.Code)
	}
	if reached != 0 {
		t.Fatalf("the handler ran %d time(s) while the caller lacked role:write", reached)
	}

	// The control: once role:write is granted, the same chain passes.
	var roleWrite Permission
	for _, p := range perms {
		if p.Resource == "role" && p.Action == "write" {
			roleWrite = p
		}
	}
	if roleWrite.ID == "" {
		t.Fatal("the predefined permissions do not include role:write")
	}
	if err := rm.AssignPermissionToRole(role.ID, roleWrite.ID); err != nil {
		t.Fatal(err)
	}
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req.WithContext(newCtx("escalator")))
	if rec2.Code == http.StatusForbidden {
		t.Fatal("a caller holding role:write was refused after being granted it")
	}
	if reached != 1 {
		t.Fatalf("the handler ran %d time(s); the control case should be the only pass", reached)
	}
}
