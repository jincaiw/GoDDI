package rbac

import (
	"context"
	"database/sql"
	"net/http"

	"github.com/jincaiw/GoDDI/internal/auth"
)

// Access is the permission set of this request. It is re-read at each
// authenticated entry point so group edits also affect existing sessions.
type Access struct {
	Roles       []Role       `json:"roles"`
	Permissions []Permission `json:"permissions"`
}

type accessKey struct{}

func (a *Access) RoleIDs() []string {
	ids := make([]string, 0, len(a.Roles))
	for _, role := range a.Roles {
		ids = append(ids, role.ID)
	}
	return ids
}
func (a *Access) Allows(resource, action string) bool {
	for _, p := range a.Permissions {
		if p.Resource == resource && p.Action == action {
			return true
		}
	}
	return false
}

func WithAccess(ctx context.Context, a *Access) context.Context {
	return context.WithValue(WithRoleIDs(ctx, a.RoleIDs()), accessKey{}, a)
}
func CurrentAccess(ctx context.Context) *Access {
	a, _ := ctx.Value(accessKey{}).(*Access)
	return a
}

// Resolve combines direct and group memberships in one consistent read.
// nil ceiling applies no federation policy. An empty, non-nil ceiling
// explicitly grants no roles. API token scope can only narrow the result.
func (m *RBACManager) Resolve(ctx context.Context, userID string, ceiling map[string]bool, token *auth.APIToken) (*Access, error) {
	rows, err := m.db.QueryContext(ctx, `WITH membership(role_id) AS (
 SELECT role_id FROM user_roles WHERE user_id=? UNION
 SELECT gr.role_id FROM group_roles gr JOIN user_groups g ON g.group_id=gr.group_id WHERE g.user_id=?
 )
 SELECT r.id,r.name,coalesce(r.description,''),r.is_builtin,r.created_at,r.updated_at,
 coalesce(p.id,''),coalesce(p.resource,''),coalesce(p.action,''),coalesce(p.description,'')
 FROM membership JOIN roles r ON r.id=membership.role_id
 LEFT JOIN role_permissions rp ON rp.role_id=r.id LEFT JOIN permissions p ON p.id=rp.permission_id
 ORDER BY r.name,r.id,p.resource,p.action`, userID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	a := &Access{Roles: []Role{}, Permissions: []Permission{}}
	seen := map[string]bool{}
	for rows.Next() {
		var role Role
		var p Permission
		var created, updated sql.NullTime
		if err = rows.Scan(&role.ID, &role.Name, &role.Description, &role.IsBuiltin, &created, &updated, &p.ID, &p.Resource, &p.Action, &p.Description); err != nil {
			return nil, err
		}
		if ceiling != nil && !ceiling[role.ID] {
			continue
		}
		if n := len(a.Roles); n == 0 || a.Roles[n-1].ID != role.ID {
			role.CreatedAt, role.UpdatedAt = created.Time, updated.Time
			a.Roles = append(a.Roles, role)
		}
		if p.ID == "" || seen[p.ID] {
			continue
		}
		if token != nil && ((token.IsReadonly && p.Action != "read") || !auth.TokenScopeAllows(token.Scope, p.Resource, p.Action)) {
			continue
		}
		a.Permissions = append(a.Permissions, p)
		seen[p.ID] = true
	}
	return a, rows.Err()
}

func (m *RBACManager) RequestPermission(r *http.Request, resource, action string) (bool, error) {
	if current := CurrentAccess(r.Context()); current != nil {
		return current.Allows(resource, action), nil
	}
	return m.CheckPermission(GetUserID(r.Context()), resource, action)
}

func (m *RBACManager) requestRoles(r *http.Request) ([]Role, error) {
	if current := CurrentAccess(r.Context()); current != nil {
		return current.Roles, nil
	}
	return m.GetUserRoles(GetUserID(r.Context()))
}
