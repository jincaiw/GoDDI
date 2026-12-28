package zone

import (
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
)

// ZonePermission grants one user or group (role) access to a zone.
// Zones without any permission rows keep the global-RBAC-only behavior;
// zones with rows restrict access to the listed principals, intersected
// with global RBAC (Technitium Zone Permissions parity).
type ZonePermission struct {
	ID            string `json:"id"`
	ZoneID        string `json:"zone_id"`
	PrincipalType string `json:"principal_type"` // "user" | "group"
	PrincipalID   string `json:"principal_id"`
	CanView       bool   `json:"can_view"`
	CanModify     bool   `json:"can_modify"`
	CanDelete     bool   `json:"can_delete"`
}

// GetZonePermissions returns the permission rows configured for a zone.
func (m *ZoneManager) GetZonePermissions(zoneID string) ([]ZonePermission, error) {
	return listZonePermissions(m.db, zoneID)
}

func listZonePermissions(db interface {
	Query(string, ...any) (*sql.Rows, error)
}, zoneID string) ([]ZonePermission, error) {
	if zoneID == "" {
		return nil, fmt.Errorf("zone id is required")
	}

	rows, err := db.Query(`
		SELECT id, zone_id, principal_type, principal_id, can_view, can_modify, can_delete
		FROM dns_zone_permissions WHERE zone_id = ? ORDER BY principal_type, principal_id
	`, zoneID)
	if err != nil {
		return nil, fmt.Errorf("querying zone permissions: %w", err)
	}
	defer rows.Close()

	var perms []ZonePermission
	for rows.Next() {
		var p ZonePermission
		if err := rows.Scan(&p.ID, &p.ZoneID, &p.PrincipalType, &p.PrincipalID,
			&p.CanView, &p.CanModify, &p.CanDelete); err != nil {
			return nil, err
		}
		perms = append(perms, p)
	}
	return perms, rows.Err()
}

// SetZonePermissions replaces the full permission list of a zone.
// An empty list clears custom permissions (reverting to global-RBAC-only).
func (m *ZoneManager) SetZonePermissions(zoneID string, perms []ZonePermission) error {
	if zoneID == "" {
		return fmt.Errorf("zone id is required")
	}

	// Validate the zone exists.
	if _, err := m.GetZone(zoneID); err != nil {
		return err
	}

	// Validate principal types before touching the table.
	for _, p := range perms {
		if p.PrincipalType != "user" && p.PrincipalType != "group" {
			return fmt.Errorf("invalid principal_type: %s", p.PrincipalType)
		}
		if p.PrincipalID == "" {
			return fmt.Errorf("principal_id is required")
		}
	}

	tx, err := m.db.Begin()
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.Exec("DELETE FROM dns_zone_permissions WHERE zone_id = ?", zoneID); err != nil {
		return fmt.Errorf("clearing zone permissions: %w", err)
	}

	for _, p := range perms {
		id := p.ID
		if id == "" {
			id = uuid.New().String()
		}
		if _, err := tx.Exec(`
			INSERT INTO dns_zone_permissions (id, zone_id, principal_type, principal_id, can_view, can_modify, can_delete)
			VALUES (?, ?, ?, ?, ?, ?, ?)
		`, id, zoneID, p.PrincipalType, p.PrincipalID, p.CanView, p.CanModify, p.CanDelete); err != nil {
			return fmt.Errorf("inserting zone permission: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing zone permissions: %w", err)
	}
	return nil
}

// ZoneHasCustomPermissions reports whether a zone has an explicit permission
// list configured.
func (m *ZoneManager) ZoneHasCustomPermissions(zoneID string) (bool, error) {
	var count int
	err := m.db.QueryRow("SELECT COUNT(*) FROM dns_zone_permissions WHERE zone_id = ?", zoneID).Scan(&count)
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// ZonePermissionAllows checks whether the given user (and their group/role
// ids) may perform action ("view"/"modify"/"delete") on the zone. A zone
// without explicit permission rows allows everything (global RBAC governs).
func (m *ZoneManager) ZonePermissionAllows(zoneID, userID string, groupIDs []string, action string) (bool, error) {
	perms, err := m.GetZonePermissions(zoneID)
	if err != nil {
		return false, err
	}
	return permissionsAllow(perms, userID, groupIDs, action), nil
}

func permissionsAllow(perms []ZonePermission, userID string, groupIDs []string, action string) bool {
	if len(perms) == 0 {
		return true
	}

	groupSet := make(map[string]bool, len(groupIDs))
	for _, g := range groupIDs {
		groupSet[g] = true
	}

	allowed := false
	for _, p := range perms {
		matches := (p.PrincipalType == "user" && p.PrincipalID == userID) ||
			(p.PrincipalType == "group" && groupSet[p.PrincipalID])
		if !matches {
			continue
		}
		switch action {
		case "view":
			if p.CanView {
				allowed = true
			}
		case "modify":
			if p.CanModify {
				allowed = true
			}
		case "delete":
			if p.CanDelete {
				allowed = true
			}
		}
		if allowed {
			return true
		}
	}
	return false
}

// Subject is supplied by the authenticated handler, never by JSON. A nil
// subject is reserved for internal work, such as publishing the complete zone.
type Subject struct {
	User  string
	Roles []string
}

// Apply the same allowlist before counting and paging, including record
// searches which span several zones. The column is a package constant.
func (s *Subject) viewPredicate(column string) (string, []any) {
	return s.permissionPredicate(column, "can_view")
}
func (s *Subject) permissionPredicate(column, flag string) (string, []any) {
	roles, _ := json.Marshal(s.Roles)
	return `(NOT EXISTS(SELECT 1 FROM dns_zone_permissions p WHERE p.zone_id=` + column + `)
 OR EXISTS(SELECT 1 FROM dns_zone_permissions p WHERE p.zone_id=` + column + ` AND p.` + flag + `=1
 AND ((p.principal_type='user' AND p.principal_id=?) OR (p.principal_type='group' AND p.principal_id IN (SELECT value FROM json_each(?))))))`, []any{s.User, string(roles)}
}

// RevisionViewPredicate scopes configuration history before counting or paging.
func (s *Subject) RevisionViewPredicate(modify bool) (string, []any) {
	if modify {
		return s.permissionPredicate("resource_id", "can_modify")
	}
	return s.viewPredicate("resource_id")
}

func (s *Subject) allowsTx(tx *sql.Tx, zoneID, action string) error {
	if s == nil {
		return nil
	}
	perms, err := listZonePermissions(tx, zoneID)
	if err != nil {
		return err
	}
	if !permissionsAllow(perms, s.User, s.Roles, action) {
		return ErrImportDenied
	}
	return nil
}

// Rights is the object-specific half of the permission matrix.
type Rights struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Read   bool   `json:"read"`
	Write  bool   `json:"write"`
	Delete bool   `json:"delete"`
}

// RightsFor returns each zone visible to the reviewing administrator and
// the ACL of the subject being reviewed. An empty ACL delegates to RBAC.
func (m *ZoneManager) RightsFor(reviewer, subject Subject, after string) ([]Rights, error) {
	filter, args := reviewer.viewPredicate("dns_zones.id")
	ids, _ := json.Marshal(subject.Roles)
	rows, err := m.db.Query(`WITH visible AS (SELECT id,name FROM dns_zones WHERE id>? AND `+filter+` ORDER BY id LIMIT 101),
 allowed AS (SELECT p.* FROM dns_zone_permissions p WHERE (p.principal_type='user' AND p.principal_id=?) OR (p.principal_type='group' AND p.principal_id IN (SELECT value FROM json_each(?))))
 SELECT v.id,v.name,coalesce(max(a.can_view),count(p.id)=0),coalesce(max(a.can_modify),count(p.id)=0),coalesce(max(a.can_delete),count(p.id)=0)
 FROM visible v LEFT JOIN dns_zone_permissions p ON p.zone_id=v.id LEFT JOIN allowed a ON a.id=p.id GROUP BY v.id,v.name ORDER BY v.id`, after, args[0], args[1], subject.User, string(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var rights []Rights
	for rows.Next() {
		var a Rights
		if err = rows.Scan(&a.ID, &a.Name, &a.Read, &a.Write, &a.Delete); err != nil {
			return nil, err
		}
		rights = append(rights, a)
	}
	return rights, rows.Err()
}
