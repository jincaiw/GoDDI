package v2handler

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/api/v2contract"
	"github.com/jincaiw/GoDDI/internal/audit"
	"github.com/jincaiw/GoDDI/internal/rbac"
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

// CreateSecurityRole handles POST /api/v2/security/roles.
//
// Security objects are written directly; they are not configuration drafts.
// An unknown permission is refused rather than ignored -- silently dropping
// it would leave the operator believing a role grants access it does not.
// The write is audited with the real actor from the session context.
func CreateSecurityRole(w http.ResponseWriter, r *http.Request) {
	key, err := v2contract.IdempotencyKey(r)
	if err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	db, ok := controlDB()
	if !ok {
		writeV2Error(w, http.StatusServiceUnavailable, "system services are not initialized")
		return
	}
	scope := "post-security-roles"
	digest := requestDigest(r)
	if prior, err := findIdempotent(db, boundScope(r, scope), key, digest); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	} else if prior != nil {
		replayStoredMutation(w, prior)
		return
	}
	var body struct {
		Name           string   `json:"name"`
		Permissions    []string `json:"permissions"`
		ResourceScopes []string `json:"resourceScopes"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a JSON body is required")
		return
	}
	if strings.TrimSpace(body.Name) == "" || len(body.Name) > 4096 {
		writeV2Error(w, http.StatusBadRequest, "name must be 1-4096 characters")
		return
	}
	if len(body.Permissions) > 1000 || len(body.ResourceScopes) > 1000 {
		writeV2Error(w, http.StatusBadRequest, "a list exceeds the contract max items")
		return
	}

	// Verify every named permission before writing anything.
	type perm struct {
		id             string
		resourceAction string
	}
	resolved := make([]perm, 0, len(body.Permissions))
	for _, pa := range body.Permissions {
		parts := strings.SplitN(pa, ":", 2)
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			writeV2Error(w, http.StatusBadRequest,
				"each permission must be 'resource:action'")
			return
		}
		var id string
		if err := db.QueryRow(
			`SELECT id FROM permissions WHERE resource = ? AND action = ?`,
			parts[0], parts[1]).Scan(&id); err != nil {
			writeV2Error(w, http.StatusBadRequest,
				"unknown permission: "+pa)
			return
		}
		resolved = append(resolved, perm{id, pa})
	}

	id := uuid.New().String()
	tx, err := db.Begin()
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "starting the role write failed")
		return
	}
	defer func() { _ = tx.Rollback() }()
	var exists int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM roles WHERE name = ?`, body.Name).Scan(&exists); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "checking the role name failed")
		return
	}
	if exists > 0 {
		writeV2Error(w, http.StatusConflict, "a role with this name already exists")
		return
	}
	if _, err := tx.Exec(`INSERT INTO roles (id, name) VALUES (?, ?)`, id, body.Name); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "creating the role failed")
		return
	}
	for _, p := range resolved {
		if _, err := tx.Exec(
			`INSERT INTO role_permissions (role_id, permission_id) VALUES (?, ?)`,
			id, p.id); err != nil {
			writeV2Error(w, http.StatusInternalServerError, "granting a permission failed")
			return
		}
	}
	if err := tx.Commit(); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "committing the role failed")
		return
	}
	granted := make([]string, 0, len(resolved))
	for _, p := range resolved {
		granted = append(granted, p.resourceAction)
	}
	am := audit.NewAuditManager(db)
	_ = am.Log(audit.LogEntry{
		UserID: rbac.GetUserID(r.Context()), Username: rbac.GetUsername(r.Context()),
		Action: "create", ResourceType: "role", ResourceID: id,
		Detail: "name=" + body.Name, SourceIP: r.RemoteAddr,
		UserAgent: r.UserAgent(), Success: true,
	})
	role := SecurityRole{
		Name: body.Name, Permissions: granted, ResourceScopes: []string{},
		ID: id, Revision: "0",
	}
	payload, err := json.Marshal(role)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "encoding the role failed")
		return
	}
	if err := saveIdempotent(db, boundScope(r, scope), key, digest, http.StatusCreated, payload); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	writeV2JSON(w, http.StatusCreated, role)
}

// unprovisionableHash is stored for a user created through v2, which has no
// password field in its contract. No bcrypt or argon hash can equal this
// string, so the account cannot authenticate until provision sets a real
// credential. Storing a guessable placeholder would be a backdoor.
const unprovisionableHash = "!unprovisioned-v2-user"

// CreateSecurityUser handles POST /api/v2/security/users.
//
// The contract permits only enabled=false: a user is created without a
// credential and must be provisioned before it can be used. Role ids are
// resolved before the write so a user is never left with a grant to a role
// that does not exist.
func CreateSecurityUser(w http.ResponseWriter, r *http.Request) {
	key, err := v2contract.IdempotencyKey(r)
	if err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	db, ok := controlDB()
	if !ok {
		writeV2Error(w, http.StatusServiceUnavailable, "system services are not initialized")
		return
	}
	scope := "post-security-users"
	digest := requestDigest(r)
	if prior, err := findIdempotent(db, boundScope(r, scope), key, digest); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	} else if prior != nil {
		replayStoredMutation(w, prior)
		return
	}
	var body struct {
		Username    string   `json:"username"`
		DisplayName string   `json:"displayName"`
		Enabled     bool     `json:"enabled"`
		RoleIDs     []string `json:"roleIds"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a JSON body is required")
		return
	}
	// enabled has const:false in the contract. An enabled user here would have
	// no credential and would break that guarantee.
	if body.Enabled {
		writeV2Error(w, http.StatusUnprocessableEntity,
			"a newly created v2 user must be disabled until it is provisioned")
		return
	}
	if strings.TrimSpace(body.Username) == "" || len(body.Username) > 4096 {
		writeV2Error(w, http.StatusBadRequest, "username must be 1-4096 characters")
		return
	}
	if strings.TrimSpace(body.DisplayName) == "" || len(body.DisplayName) > 4096 {
		writeV2Error(w, http.StatusBadRequest, "displayName must be 1-4096 characters")
		return
	}
	if len(body.RoleIDs) > 1000 {
		writeV2Error(w, http.StatusBadRequest, "too many role ids")
		return
	}
	for _, rid := range body.RoleIDs {
		parsed, err := uuid.Parse(rid)
		if err != nil {
			writeV2Error(w, http.StatusBadRequest, "each roleId must be a UUID")
			return
		}
		var exists int
		if err := db.QueryRow(`SELECT COUNT(*) FROM roles WHERE id = ?`, parsed.String()).
			Scan(&exists); err != nil || exists == 0 {
			writeV2Error(w, http.StatusBadRequest, "unknown role: "+rid)
			return
		}
	}

	id := uuid.New().String()
	tx, err := db.Begin()
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "starting the user write failed")
		return
	}
	defer func() { _ = tx.Rollback() }()
	var dup int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM users WHERE username = ?`, body.Username).
		Scan(&dup); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "checking the username failed")
		return
	}
	if dup > 0 {
		writeV2Error(w, http.StatusConflict, "username already exists")
		return
	}
	if _, err := tx.Exec(`
		INSERT INTO users (id, username, password_hash, display_name, enabled, must_change_password)
		VALUES (?, ?, ?, ?, 0, 1)`,
		id, body.Username, unprovisionableHash, body.DisplayName); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "creating the user failed")
		return
	}
	for _, rid := range body.RoleIDs {
		if _, err := tx.Exec(
			`INSERT INTO user_roles (user_id, role_id) VALUES (?, ?)`,
			id, rid); err != nil {
			writeV2Error(w, http.StatusInternalServerError, "granting a role failed")
			return
		}
	}
	if err := tx.Commit(); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "committing the user failed")
		return
	}
	am := audit.NewAuditManager(db)
	_ = am.Log(audit.LogEntry{
		UserID: rbac.GetUserID(r.Context()), Username: rbac.GetUsername(r.Context()),
		Action: "create", ResourceType: "user", ResourceID: id,
		Detail: "username=" + body.Username, SourceIP: r.RemoteAddr,
		UserAgent: r.UserAgent(), Success: true,
	})
	roles := append([]string{}, body.RoleIDs...)
	u := SecurityUser{
		Username: body.Username, DisplayName: body.DisplayName,
		Enabled: false, RoleIDs: roles, ID: id, Revision: "0",
	}
	payload, err := json.Marshal(u)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "encoding the user failed")
		return
	}
	if err := saveIdempotent(db, boundScope(r, scope), key, digest, http.StatusCreated, payload); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	writeV2JSON(w, http.StatusCreated, u)
}

// DeleteSecurityToken handles DELETE /api/v2/security/tokens/{id}.
//
// Revocation is idempotent at the storage level (enabled stays 0), but a
// nonexistent id is a 404 rather than a silent success: an operator who
// revokes an id that never existed should learn that, not believe a token was
// removed when it was not.
func DeleteSecurityToken(w http.ResponseWriter, r *http.Request) {
	db, ok := controlDB()
	if !ok {
		writeV2Error(w, http.StatusServiceUnavailable, "system services are not initialized")
		return
	}
	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "token id must be a UUID")
		return
	}
	res, err := db.Exec(`
		UPDATE api_tokens SET enabled = 0, updated_at = datetime('now')
		WHERE id = ? AND enabled = 1`, id)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "revoking the token failed")
		return
	}
	n, err := res.RowsAffected()
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading the revoke result failed")
		return
	}
	if n == 0 {
		var exists int
		if err := db.QueryRow(`SELECT COUNT(*) FROM api_tokens WHERE id = ?`, id).
			Scan(&exists); err != nil || exists == 0 {
			writeV2Error(w, http.StatusNotFound, "token not found")
			return
		}
		// Already disabled: revocation is a no-op with a success status.
	}
	am := audit.NewAuditManager(db)
	_ = am.Log(audit.LogEntry{
		UserID: rbac.GetUserID(r.Context()), Username: rbac.GetUsername(r.Context()),
		Action: "revoke", ResourceType: "token", ResourceID: id,
		SourceIP: r.RemoteAddr, UserAgent: r.UserAgent(), Success: true,
	})
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}
