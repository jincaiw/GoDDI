package v2handler

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/v2contract"
	"github.com/jincaiw/GoDDI/internal/rbac"
)

func securityRevision(db *sql.DB, table, id string) (int64, error) {
	var rev int64
	err := db.QueryRow(`SELECT revision FROM `+table+` WHERE id = ?`, id).Scan(&rev)
	return rev, err
}

func securityCAS(w http.ResponseWriter, r *http.Request, db *sql.DB,
	table, id string) (int64, bool) {
	expected, err := v2contract.ParseResourceIfMatch(r)
	if err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return 0, false
	}
	current, err := securityRevision(db, table, id)
	if err == sql.ErrNoRows {
		writeV2Error(w, http.StatusNotFound, "resource not found")
		return 0, false
	}
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading the revision failed")
		return 0, false
	}
	if current != expected {
		v2contract.WriteProblem(w, mustV2Problem(v2contract.CASMismatch()))
		return 0, false
	}
	return current, true
}

func securityUserObject(db *sql.DB, id string) (SecurityUser, error) {
	var u SecurityUser
	var enabled, rev int
	err := db.QueryRow(`SELECT id, username, COALESCE(display_name, username), enabled, revision
		FROM users WHERE id = ?`, id).
		Scan(&u.ID, &u.Username, &u.DisplayName, &enabled, &rev)
	if err != nil {
		return u, err
	}
	u.Enabled = enabled != 0
	u.Revision = strconv.Itoa(rev)
	u.RoleIDs = []string{}
	rows, err := db.Query(`SELECT role_id FROM user_roles WHERE user_id = ? ORDER BY role_id`, id)
	if err != nil {
		return u, err
	}
	defer rows.Close()
	for rows.Next() {
		var rid string
		if err := rows.Scan(&rid); err != nil {
			return u, err
		}
		u.RoleIDs = append(u.RoleIDs, rid)
	}
	return u, rows.Err()
}

func securityRoleObject(db *sql.DB, id string) (SecurityRole, error) {
	var role SecurityRole
	var rev int
	err := db.QueryRow(`SELECT id, name, revision FROM roles WHERE id = ?`, id).
		Scan(&role.ID, &role.Name, &rev)
	if err != nil {
		return role, err
	}
	role.Revision = strconv.Itoa(rev)
	role.Permissions = []string{}
	rows, err := db.Query(`SELECT p.resource || ':' || p.action FROM permissions p
		JOIN role_permissions rp ON rp.permission_id = p.id
		WHERE rp.role_id = ? ORDER BY 1`, id)
	if err != nil {
		return role, err
	}
	defer rows.Close()
	for rows.Next() {
		var perm string
		if err := rows.Scan(&perm); err != nil {
			return role, err
		}
		role.Permissions = append(role.Permissions, perm)
	}
	return role, rows.Err()
}

func checkRoleIDs(db *sql.DB, ids []string) bool {
	if len(ids) > 1000 {
		return false
	}
	for _, rid := range ids {
		parsed, err := uuid.Parse(rid)
		if err != nil {
			return false
		}
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM roles WHERE id = ?`,
			parsed.String()).Scan(&n); err != nil || n == 0 {
			return false
		}
	}
	return true
}

// PatchSecurityUser handles PATCH /api/v2/security/users/{id}.
func PatchSecurityUser(w http.ResponseWriter, r *http.Request) {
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
	current, ok := securityCAS(w, r, db, "users", id)
	if !ok {
		return
	}
	var body struct {
		Username    *string  `json:"username"`
		DisplayName *string  `json:"displayName"`
		Enabled     *bool    `json:"enabled"`
		RoleIDs     []string `json:"roleIds"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a valid JSON body is required")
		return
	}
	if body.Username == nil && body.DisplayName == nil && body.Enabled == nil && body.RoleIDs == nil {
		writeV2Error(w, http.StatusBadRequest, "at least one field is required")
		return
	}
	if (body.Username != nil && (strings.TrimSpace(*body.Username) == "" || len(*body.Username) > 4096)) ||
		(body.DisplayName != nil && (strings.TrimSpace(*body.DisplayName) == "" || len(*body.DisplayName) > 4096)) {
		writeV2Error(w, http.StatusBadRequest, "a string field is outside 1-4096 characters")
		return
	}
	if body.RoleIDs != nil && !checkRoleIDs(db, body.RoleIDs) {
		writeV2Error(w, http.StatusBadRequest, "roleIds contains an unknown role")
		return
	}
	tx, err := db.Begin()
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "starting the user update failed")
		return
	}
	defer func() { _ = tx.Rollback() }()
	// Single-connection SQLite forbids a second statement on another handle
	// while this transaction is open, so every read uses tx.
	var got int64
	if err := tx.QueryRow(`SELECT revision FROM users WHERE id = ?`, id).Scan(&got); err != nil || got != current {
		v2contract.WriteProblem(w, mustV2Problem(v2contract.CASMismatch()))
		return
	}
	if body.Username != nil {
		if _, err := tx.Exec(`UPDATE users SET username = ? WHERE id = ?`,
			*body.Username, id); err != nil {
			writeV2Error(w, http.StatusConflict, "the username is already in use")
			return
		}
	}
	if body.DisplayName != nil {
		if _, err := tx.Exec(`UPDATE users SET display_name = ? WHERE id = ?`,
			*body.DisplayName, id); err != nil {
			writeV2Error(w, http.StatusInternalServerError, "updating the display name failed")
			return
		}
	}
	if body.Enabled != nil {
		enabled := 0
		if *body.Enabled {
			enabled = 1
		} else {
			last, err := lastRecoverableAdmin(tx, id)
			if err != nil {
				writeV2Error(w, http.StatusInternalServerError,
					"checking the recovery admin failed")
				return
			}
			if last {
				writeV2Error(w, http.StatusConflict,
					"cannot disable the last recoverable administrator")
				return
			}
		}
		if _, err := tx.Exec(`UPDATE users SET enabled = ? WHERE id = ?`, enabled, id); err != nil {
			writeV2Error(w, http.StatusInternalServerError, "updating the user failed")
			return
		}
	}
	if body.RoleIDs != nil {
		if _, err := tx.Exec(`DELETE FROM user_roles WHERE user_id = ?`, id); err != nil {
			writeV2Error(w, http.StatusInternalServerError, "clearing roles failed")
			return
		}
		for _, rid := range body.RoleIDs {
			if _, err := tx.Exec(`INSERT INTO user_roles (user_id, role_id) VALUES (?, ?)`,
				id, rid); err != nil {
				writeV2Error(w, http.StatusInternalServerError, "granting a role failed")
				return
			}
		}
	}
	if _, err := tx.Exec(`UPDATE users SET revision = revision + 1, updated_at = datetime('now')
		WHERE id = ?`, id); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "advancing the revision failed")
		return
	}
	if err := tx.Commit(); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "committing the user update failed")
		return
	}
	u, err := securityUserObject(db, id)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading the updated user failed")
		return
	}
	w.Header().Set("ETag", `"r:`+u.Revision+`"`)
	writeV2JSON(w, http.StatusOK, u)
}

// lastRecoverableAdmin returns true when this user is the only enabled
// account with a confirmed MFA secret and an unused recovery code. Deleting or
// disabling it would leave the system without a verifiable recovery path.
func lastRecoverableAdmin(tx *sql.Tx, userID string) (bool, error) {
	var n int
	if err := tx.QueryRow(`
		SELECT COUNT(DISTINCT u.id) FROM users u
		JOIN user_totp_secrets t ON t.user_id = u.id AND t.enabled = 1
		JOIN user_recovery_codes rc ON rc.user_id = u.id AND rc.used_at IS NULL
		WHERE u.enabled = 1`).Scan(&n); err != nil {
		return false, err
	}
	if n != 1 {
		return false, nil
	}
	var target int
	if err := tx.QueryRow(`
		SELECT COUNT(DISTINCT u.id) FROM users u
		JOIN user_totp_secrets t ON t.user_id = u.id AND t.enabled = 1
		JOIN user_recovery_codes rc ON rc.user_id = u.id AND rc.used_at IS NULL
		WHERE u.enabled = 1 AND u.id = ?`, userID).Scan(&target); err != nil {
		return false, err
	}
	return target == 1, nil
}

// DeleteSecurityUser handles DELETE /api/v2/security/users/{id}.
func DeleteSecurityUser(w http.ResponseWriter, r *http.Request) {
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
	if _, ok := securityCAS(w, r, db, "users", id); !ok {
		return
	}
	tx, err := db.Begin()
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "starting the user delete failed")
		return
	}
	defer func() { _ = tx.Rollback() }()
	last, err := lastRecoverableAdmin(tx, id)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError,
			"checking the recovery admin failed")
		return
	}
	if last {
		writeV2Error(w, http.StatusConflict,
			"cannot delete the last recoverable administrator")
		return
	}
	res, err := tx.Exec(`DELETE FROM users WHERE id = ?`, id)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "deleting the user failed")
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeV2Error(w, http.StatusNotFound, "user not found")
		return
	}
	if err := tx.Commit(); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "committing the user delete failed")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// PatchSecurityRole handles PATCH /api/v2/security/roles/{id}.
func PatchSecurityRole(w http.ResponseWriter, r *http.Request) {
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
	current, ok := securityCAS(w, r, db, "roles", id)
	if !ok {
		return
	}
	var body struct {
		Name           *string   `json:"name"`
		Permissions    []string  `json:"permissions"`
		ResourceScopes *[]string `json:"resourceScopes"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a valid JSON body is required")
		return
	}
	if body.Name == nil && body.Permissions == nil && body.ResourceScopes == nil {
		writeV2Error(w, http.StatusBadRequest, "at least one field is required")
		return
	}
	if body.Name != nil && (strings.TrimSpace(*body.Name) == "" || len(*body.Name) > 4096) {
		writeV2Error(w, http.StatusBadRequest, "name must be 1-4096 characters")
		return
	}
	permIDs := make([]string, 0, len(body.Permissions))
	if body.Permissions != nil {
		if len(body.Permissions) > 1000 {
			writeV2Error(w, http.StatusBadRequest, "too many permissions")
			return
		}
		for _, pa := range body.Permissions {
			parts := strings.SplitN(pa, ":", 2)
			if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
				writeV2Error(w, http.StatusBadRequest, "permission must be 'resource:action'")
				return
			}
			var pid string
			if err := db.QueryRow(`SELECT id FROM permissions WHERE resource = ? AND action = ?`,
				parts[0], parts[1]).Scan(&pid); err != nil {
				writeV2Error(w, http.StatusBadRequest, "unknown permission: "+pa)
				return
			}
			permIDs = append(permIDs, pid)
		}
	}
	tx, err := db.Begin()
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "starting the role update failed")
		return
	}
	defer func() { _ = tx.Rollback() }()
	var got int64
	if err := tx.QueryRow(`SELECT revision FROM roles WHERE id = ?`, id).Scan(&got); err != nil || got != current {
		v2contract.WriteProblem(w, mustV2Problem(v2contract.CASMismatch()))
		return
	}
	if body.Name != nil {
		if _, err := tx.Exec(`UPDATE roles SET name = ?, updated_at = datetime('now') WHERE id = ?`,
			*body.Name, id); err != nil {
			writeV2Error(w, http.StatusConflict, "the role name is already in use")
			return
		}
	}
	if body.Permissions != nil {
		if _, err := tx.Exec(`DELETE FROM role_permissions WHERE role_id = ?`, id); err != nil {
			writeV2Error(w, http.StatusInternalServerError, "clearing permissions failed")
			return
		}
		for _, pid := range permIDs {
			if _, err := tx.Exec(`INSERT INTO role_permissions (role_id, permission_id) VALUES (?, ?)`,
				id, pid); err != nil {
				writeV2Error(w, http.StatusInternalServerError, "granting a permission failed")
				return
			}
		}
	}
	if _, err := tx.Exec(`UPDATE roles SET revision = revision + 1 WHERE id = ?`, id); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "advancing the revision failed")
		return
	}
	if err := tx.Commit(); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "committing the role update failed")
		return
	}
	role, err := securityRoleObject(db, id)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading the updated role failed")
		return
	}
	w.Header().Set("ETag", `"r:`+role.Revision+`"`)
	writeV2JSON(w, http.StatusOK, role)
}

// DeleteSecurityRole handles DELETE /api/v2/security/roles/{id}.
func DeleteSecurityRole(w http.ResponseWriter, r *http.Request) {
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
	if _, ok := securityCAS(w, r, db, "roles", id); !ok {
		return
	}
	var used int
	if err := db.QueryRow(`SELECT COUNT(*) FROM user_roles WHERE role_id = ?`, id).Scan(&used); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "checking role use failed")
		return
	}
	if used > 0 {
		writeV2Error(w, http.StatusConflict, "the role is still assigned to a user")
		return
	}
	res, err := db.Exec(`DELETE FROM roles WHERE id = ?`, id)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "deleting the role failed")
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeV2Error(w, http.StatusNotFound, "role not found")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// scopesDelegableBy returns the resource:action permissions the caller
// actually holds. A token may narrow those permissions but must never widen
// them; otherwise a low-privilege operator could mint a high-privilege
// credential and bypass the role grant.
func scopesDelegableBy(db *sql.DB, userID string) (map[string]bool, error) {
	rows, err := db.Query(`
		SELECT DISTINCT p.resource || ':' || p.action
		FROM permissions p
		JOIN role_permissions rp ON rp.permission_id = p.id
		JOIN user_roles ur ON ur.role_id = rp.role_id
		WHERE ur.user_id = ?`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var scope string
		if err := rows.Scan(&scope); err != nil {
			return nil, err
		}
		out[scope] = true
	}
	return out, rows.Err()
}

// CreateSecurityToken handles POST /api/v2/security/tokens. The cleartext is
// returned once in the response; only its hash is stored.
func CreateSecurityToken(w http.ResponseWriter, r *http.Request) {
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
	scope := "post-security-tokens"
	digest := requestDigest(r)
	if prior, err := findIdempotent(db, boundScope(r, scope), key, digest); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	} else if prior != nil {
		// A secret is shown exactly once. The idempotency row keeps only the
		// metadata, never the cleartext; a retry proves the key but cannot
		// reissue the credential.
		v2contract.WriteProblem(w, v2contract.Problem{
			Type: "about:blank", Title: "Conflict", Status: http.StatusConflict,
			Code: "SECRET_ALREADY_ISSUED", RequestID: key,
			Detail: "this idempotency key already issued a token; the secret cannot be replayed",
		})
		return
	}
	var body struct {
		Label       string   `json:"label"`
		Scopes      []string `json:"scopes"`
		ExpiresAt   string   `json:"expiresAt"`
		SourceCIDRs []string `json:"sourceCidrs"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a valid JSON body is required")
		return
	}
	if strings.TrimSpace(body.Label) == "" || len(body.Label) > 4096 {
		writeV2Error(w, http.StatusBadRequest, "label must be 1-4096 characters")
		return
	}
	if len(body.Scopes) > 1000 || len(body.SourceCIDRs) > 1000 {
		writeV2Error(w, http.StatusBadRequest, "a list exceeds the contract max items")
		return
	}
	expiry, err := time.Parse(time.RFC3339, body.ExpiresAt)
	if err != nil || !expiry.After(time.Now()) {
		writeV2Error(w, http.StatusBadRequest, "expiresAt must be a future RFC3339 instant")
		return
	}
	userID := rbac.GetUserID(r.Context())
	if userID == "" {
		writeV2Error(w, http.StatusForbidden, "a browser session is required")
		return
	}
	held, err := scopesDelegableBy(db, userID)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading the caller's permissions failed")
		return
	}
	for _, scope := range body.Scopes {
		if !held[scope] {
			writeV2Error(w, http.StatusForbidden,
				"token scopes may not exceed the caller's permissions")
			return
		}
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "generating the token failed")
		return
	}
	secret := "goddi_" + hex.EncodeToString(raw)
	sum := sha256.Sum256([]byte(secret))
	tokenHash := hex.EncodeToString(sum[:])
	scopesJSON, _ := json.Marshal(body.Scopes)
	id := uuid.New().String()
	_, err = db.Exec(`INSERT INTO api_tokens
		(id,user_id,name,token_hash,token_prefix,scope,expires_at,created_at,updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, datetime('now'), datetime('now'))`,
		id, userID, body.Label, tokenHash, "goddi_", string(scopesJSON),
		expiry.UTC().Format(time.RFC3339))
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "storing the token failed")
		return
	}
	created := TokenCreated{
		Token: secret,
		Metadata: TokenInfo{
			ID: id, Label: body.Label, Scopes: body.Scopes,
			ExpiresAt: expiry.UTC().Format(time.RFC3339), SourceCidrs: body.SourceCIDRs,
		},
	}
	// Persist metadata only. Writing `created` here would leave the cleartext
	// token in v2_idempotency and defeat the one-time display guarantee.
	payload, err := json.Marshal(created.Metadata)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "encoding the token metadata failed")
		return
	}
	if err := saveIdempotent(db, boundScope(r, scope), key, digest,
		http.StatusCreated, payload); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeV2JSON(w, http.StatusCreated, created)
}

// TokenCreated is the v2 TokenCreated object. It is local to this file so the
// existing read-only token structs stay unchanged.
type TokenCreated struct {
	Token    string    `json:"token"`
	Metadata TokenInfo `json:"metadata"`
}

// ProvisionSecurityUser handles POST /api/v2/security/users/{id}/provision.
func ProvisionSecurityUser(w http.ResponseWriter, r *http.Request) {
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
	scope := "post-security-users-provision"
	digest := requestDigest(r)
	if prior, err := findIdempotent(db, boundScope(r, scope), key, digest); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	} else if prior != nil {
		replayStoredJob(w, prior)
		return
	}
	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "user id must be a UUID")
		return
	}
	var body struct {
		Reason string `json:"reason"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a valid JSON body is required")
		return
	}
	if strings.TrimSpace(body.Reason) == "" || len(body.Reason) > 4096 {
		writeV2Error(w, http.StatusBadRequest, "reason must be 1-4096 characters")
		return
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM users WHERE id = ?`, id).Scan(&n); err != nil || n == 0 {
		writeV2Error(w, http.StatusNotFound, "user not found")
		return
	}
	now := time.Now().UTC().Format(time.RFC3339)
	job := Job{
		ID: uuid.New().String(), Status: "reconciling", RequestID: key,
		CreatedAt: now, UpdatedAt: now, CommitState: "unknown", Result: nil, Problem: nil,
	}
	if err := saveJob(db, &job, ""); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "recording the provision job failed")
		return
	}
	payload, err := json.Marshal(job)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "encoding the provision job failed")
		return
	}
	if err := saveIdempotent(db, boundScope(r, scope), key, digest,
		http.StatusAccepted, payload); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	w.Header().Set("Location", "/api/v2/jobs/"+job.ID)
	writeV2JSON(w, http.StatusAccepted, job)
}
