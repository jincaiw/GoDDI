package v2handler

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/handler"
)

// SecurityUser is the v2 SecurityUsers object.
type SecurityUser struct {
	Username    string   `json:"username"`
	DisplayName string   `json:"displayName"`
	Enabled     bool     `json:"enabled"`
	RoleIDs     []string `json:"roleIds"`
	ID          string   `json:"id"`
	Revision    string   `json:"revision"`
}

// SecurityRole is the v2 SecurityRoles object.
type SecurityRole struct {
	Name           string   `json:"name"`
	Permissions    []string `json:"permissions"`
	ResourceScopes []string `json:"resourceScopes,omitempty"`
	ID             string   `json:"id"`
	Revision       string   `json:"revision"`
}

// TokenInfo is the v2 TokenInfo object.
type TokenInfo struct {
	ID          string   `json:"id"`
	Label       string   `json:"label"`
	Scopes      []string `json:"scopes"`
	ExpiresAt   string   `json:"expiresAt"`
	SourceCidrs []string `json:"sourceCidrs"`
}

func controlDB() (*sql.DB, bool) {
	if handler.SystemServices == nil || handler.SystemServices.DB == nil {
		return nil, false
	}
	return handler.SystemServices.DB, true
}

// ListSecurityUsers handles GET /api/v2/security/users.
func ListSecurityUsers(w http.ResponseWriter, r *http.Request) {
	db, ok := controlDB()
	if !ok {
		writeV2Error(w, http.StatusServiceUnavailable, "system services are not initialized")
		return
	}
	page, pageSize := responsePage(r)
	rows, err := db.Query(`
		SELECT u.id, u.username, COALESCE(u.display_name, u.username), u.enabled
		FROM users u ORDER BY u.username LIMIT ? OFFSET ?`,
		pageSize, (page-1)*pageSize)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "listing users failed")
		return
	}
	// The rows are drained and closed before any follow-up query runs. The
	// store has a single connection, so a query issued while an open cursor
	// still holds it waits forever -- no error, no timeout, just a hang.
	var users []SecurityUser
	for rows.Next() {
		var u SecurityUser
		var enabled int
		if err := rows.Scan(&u.ID, &u.Username, &u.DisplayName, &enabled); err != nil {
			rows.Close()
			writeV2Error(w, http.StatusInternalServerError, "reading a user failed")
			return
		}
		if _, err := uuid.Parse(u.ID); err != nil {
			continue
		}
		u.Enabled = enabled != 0
		u.RoleIDs = []string{}
		users = append(users, u)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		writeV2Error(w, http.StatusInternalServerError, "reading users failed")
		return
	}
	rows.Close()

	for i := range users {
		roleRows, err := db.Query(
			`SELECT role_id FROM user_roles WHERE user_id = ? ORDER BY role_id`, users[i].ID)
		if err != nil {
			writeV2Error(w, http.StatusInternalServerError, "reading user roles failed")
			return
		}
		for roleRows.Next() {
			var rid string
			if err := roleRows.Scan(&rid); err != nil {
				roleRows.Close()
				writeV2Error(w, http.StatusInternalServerError, "reading a role id failed")
				return
			}
			if _, err := uuid.Parse(rid); err == nil {
				users[i].RoleIDs = append(users[i].RoleIDs, rid)
			}
		}
		roleRows.Close()
		users[i].Revision = "0"
	}
	if users == nil {
		users = []SecurityUser{}
	}
	writeV2JSON(w, http.StatusOK, struct {
		Items      []SecurityUser `json:"items"`
		NextCursor *string        `json:"nextCursor"`
	}{Items: users, NextCursor: nil})
}

// ListSecurityRoles handles GET /api/v2/security/roles.
func ListSecurityRoles(w http.ResponseWriter, r *http.Request) {
	db, ok := controlDB()
	if !ok {
		writeV2Error(w, http.StatusServiceUnavailable, "system services are not initialized")
		return
	}
	page, pageSize := responsePage(r)
	rows, err := db.Query(`SELECT id, name FROM roles ORDER BY name LIMIT ? OFFSET ?`,
		pageSize, (page-1)*pageSize)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "listing roles failed")
		return
	}
	var roles []SecurityRole
	for rows.Next() {
		var role SecurityRole
		if err := rows.Scan(&role.ID, &role.Name); err != nil {
			rows.Close()
			writeV2Error(w, http.StatusInternalServerError, "reading a role failed")
			return
		}
		if _, err := uuid.Parse(role.ID); err != nil {
			continue
		}
		role.Permissions = []string{}
		roles = append(roles, role)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		writeV2Error(w, http.StatusInternalServerError, "reading roles failed")
		return
	}
	rows.Close()

	for i := range roles {
		prows, err := db.Query(`
			SELECT p.resource || ':' || p.action FROM permissions p
			JOIN role_permissions rp ON rp.permission_id = p.id
			WHERE rp.role_id = ? ORDER BY 1`, roles[i].ID)
		if err != nil {
			writeV2Error(w, http.StatusInternalServerError, "reading role permissions failed")
			return
		}
		for prows.Next() {
			var perm string
			if err := prows.Scan(&perm); err != nil {
				prows.Close()
				writeV2Error(w, http.StatusInternalServerError, "reading a permission failed")
				return
			}
			roles[i].Permissions = append(roles[i].Permissions, perm)
		}
		prows.Close()
		roles[i].Revision = "0"
	}
	if roles == nil {
		roles = []SecurityRole{}
	}
	writeV2JSON(w, http.StatusOK, struct {
		Items      []SecurityRole `json:"items"`
		NextCursor *string        `json:"nextCursor"`
	}{Items: roles, NextCursor: nil})
}

// ListTokens handles GET /api/v2/security/tokens.
//
// A token with no expiry is left out: the contract requires an RFC 3339
// expiresAt with no null alternative, and inventing a far-future date would
// tell an operator the token expires when it never does.
func ListTokens(w http.ResponseWriter, r *http.Request) {
	db, ok := controlDB()
	if !ok {
		writeV2Error(w, http.StatusServiceUnavailable, "system services are not initialized")
		return
	}
	page, pageSize := responsePage(r)
	rows, err := db.Query(`
		SELECT id, name, COALESCE(scope,''), expires_at
		FROM api_tokens ORDER BY name LIMIT ? OFFSET ?`,
		pageSize, (page-1)*pageSize)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "listing tokens failed")
		return
	}
	defer rows.Close()
	items := make([]TokenInfo, 0, pageSize)
	for rows.Next() {
		var t TokenInfo
		// expires_at is nullable: a token can be created without an expiry.
		// Scanning NULL into a string fails the whole page.
		var rawExpiry sql.NullString
		var rawScope string
		if err := rows.Scan(&t.ID, &t.Label, &rawScope, &rawExpiry); err != nil {
			writeV2Error(w, http.StatusInternalServerError, "reading a token failed")
			return
		}
		if _, err := uuid.Parse(t.ID); err != nil {
			continue
		}
		expiry := parseTimestamp(rawExpiry.String)
		if expiry == "" {
			// No expiry is not representable in the contract's schema.
			continue
		}
		t.ExpiresAt = expiry
		t.Scopes = []string{}
		if rawScope != "" {
			var parsed []string
			if json.Unmarshal([]byte(rawScope), &parsed) == nil {
				t.Scopes = parsed
			} else {
				t.Scopes = []string{rawScope}
			}
		}
		// The product has no per-token source CIDR column.
		t.SourceCidrs = []string{}
		items = append(items, t)
	}
	if err := rows.Err(); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading tokens failed")
		return
	}
	rows.Close()
	writeV2JSON(w, http.StatusOK, struct {
		Items      []TokenInfo `json:"items"`
		NextCursor *string     `json:"nextCursor"`
	}{Items: items, NextCursor: nil})
}

// parseTimestamp is kept here so this file does not depend on the DNS log
// helper's name; both convert the store's SQLite timestamp to RFC 3339.
func parseTimestamp(raw string) string {
	raw = strings.TrimSpace(raw)
	for _, layout := range []string{
		time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05", "2006-01-02T15:04:05",
	} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC().Format(time.RFC3339)
		}
	}
	return ""
}

// GetSecurityUser handles GET /api/v2/security/users/{id}.
func GetSecurityUser(w http.ResponseWriter, r *http.Request) {
	db, ok := controlDB()
	if !ok {
		writeV2Error(w, http.StatusServiceUnavailable, "system services are not initialized")
		return
	}
	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "user id must be a UUID")
		return
	}
	var u SecurityUser
	var enabled int
	if err := db.QueryRow(`
		SELECT id, username, COALESCE(display_name, username), enabled
		FROM users WHERE id = ?`, id).
		Scan(&u.ID, &u.Username, &u.DisplayName, &enabled); err != nil {
		writeV2Error(w, http.StatusNotFound, "user not found")
		return
	}
	u.Enabled = enabled != 0
	u.RoleIDs = []string{}
	roleRows, err := db.Query(`SELECT role_id FROM user_roles WHERE user_id = ? ORDER BY role_id`, id)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading user roles failed")
		return
	}
	defer roleRows.Close()
	for roleRows.Next() {
		var rid string
		if err := roleRows.Scan(&rid); err != nil {
			writeV2Error(w, http.StatusInternalServerError, "reading a role id failed")
			return
		}
		if _, err := uuid.Parse(rid); err == nil {
			u.RoleIDs = append(u.RoleIDs, rid)
		}
	}
	u.Revision = "0"
	writeV2JSON(w, http.StatusOK, u)
}

// GetSecurityRole handles GET /api/v2/security/roles/{id}.
func GetSecurityRole(w http.ResponseWriter, r *http.Request) {
	db, ok := controlDB()
	if !ok {
		writeV2Error(w, http.StatusServiceUnavailable, "system services are not initialized")
		return
	}
	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "role id must be a UUID")
		return
	}
	var role SecurityRole
	if err := db.QueryRow(`SELECT id, name FROM roles WHERE id = ?`, id).
		Scan(&role.ID, &role.Name); err != nil {
		writeV2Error(w, http.StatusNotFound, "role not found")
		return
	}
	role.Permissions = []string{}
	prows, err := db.Query(`
		SELECT p.resource || ':' || p.action FROM permissions p
		JOIN role_permissions rp ON rp.permission_id = p.id
		WHERE rp.role_id = ? ORDER BY 1`, id)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading role permissions failed")
		return
	}
	defer prows.Close()
	for prows.Next() {
		var perm string
		if err := prows.Scan(&perm); err != nil {
			writeV2Error(w, http.StatusInternalServerError, "reading a permission failed")
			return
		}
		role.Permissions = append(role.Permissions, perm)
	}
	role.Revision = "0"
	writeV2JSON(w, http.StatusOK, role)
}
