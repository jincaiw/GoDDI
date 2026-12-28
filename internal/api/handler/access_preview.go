package handler

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/jincaiw/GoDDI/internal/api/response"
	"github.com/jincaiw/GoDDI/internal/audit"
	"github.com/jincaiw/GoDDI/internal/dns/zone"
	"github.com/jincaiw/GoDDI/internal/rbac"
)

type accessPreview struct {
	UserID      string            `json:"user_id"`
	Username    string            `json:"username"`
	Enabled     bool              `json:"enabled"`
	Bound       bool              `json:"bound"`
	Local       bool              `json:"local"`
	Groups      []string          `json:"groups"`
	Roles       []rbac.Role       `json:"roles"`
	Permissions []rbac.Permission `json:"permissions"`
	Modules     []zone.Rights     `json:"modules"`
	Zones       []zone.Rights     `json:"zones"`
	Next        string            `json:"next,omitempty"`
}

// PreviewAccess is a local simulation. No external lookup or session is
// performed, and a preview never persists group membership.
func (h *Handlers) PreviewAccess(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	var req struct {
		Groups    []string `json:"groups"`
		Federated bool     `json:"federated"`
		After     string   `json:"after"`
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	d.DisallowUnknownFields()
	if d.Decode(&req) != nil || d.Decode(new(any)) != io.EOF || len(req.Groups) > 128 || len(req.After) > 128 {
		response.BadRequest(w, "Invalid preview")
		return
	}
	ctx := r.Context()
	result := accessPreview{UserID: chi.URLParam(r, "id"), Local: true, Groups: []string{}, Zones: []zone.Rights{}}
	if err := h.db.QueryRowContext(ctx, "SELECT username,enabled FROM users WHERE id=?", result.UserID).Scan(&result.Username, &result.Enabled); err != nil {
		response.NotFound(w, "User not found")
		return
	}
	var ceiling map[string]bool
	result.Local = h.LocalAllowed(result.UserID, result.Username)
	result.Bound = !result.Local
	if result.Bound {
		result.Groups = h.OIDC.Groups()
	}
	if req.Federated {
		ceiling = h.OIDC.Ceiling(result.UserID, req.Groups)
	}
	if !result.Enabled || (req.Federated && !result.Bound) || (!req.Federated && !result.Local) {
		ceiling = map[string]bool{}
	}
	a, err := h.rbacMgr.Resolve(ctx, result.UserID, ceiling, nil)
	if err != nil {
		response.ServiceUnavailable(w, "Role membership unavailable", nil)
		return
	}
	result.Roles, result.Permissions = a.Roles, a.Permissions
	for _, name := range []string{"dns", "dhcp", "ipam"} {
		result.Modules = append(result.Modules, zone.Rights{ID: name, Read: a.Allows(name, "read"), Write: a.Allows(name, "write"), Delete: a.Allows(name, "delete")})
	}
	if viewer := rbac.CurrentAccess(ctx); viewer != nil && viewer.Allows("dns", "read") {
		result.Zones, err = zone.NewZoneManager(h.db, nil).RightsFor(*ZoneSubject(r), zone.Subject{User: result.UserID, Roles: a.RoleIDs()}, req.After)
		if err != nil {
			response.ServiceUnavailable(w, "Zone ACL unavailable", nil)
			return
		}
		if len(result.Zones) > 100 {
			result.Next = result.Zones[99].ID
			result.Zones = result.Zones[:100]
		}
		for i := range result.Zones {
			z := &result.Zones[i]
			z.Read = z.Read && a.Allows("dns", "read")
			z.Write = z.Write && a.Allows("dns", "write")
			z.Delete = z.Delete && a.Allows("dns", "delete")
		}
	}
	if err := h.auditMgr.Log(audit.LogEntry{UserID: rbac.GetUserID(ctx), Username: rbac.GetUsername(ctx), Action: "access_preview", ResourceType: "user", ResourceID: result.UserID, Detail: fmt.Sprintf("federated=%t role_count=%d permission_count=%d", req.Federated, len(a.Roles), len(a.Permissions)), SourceIP: getClientIP(r), UserAgent: r.UserAgent(), Success: true}); err != nil {
		response.ServiceUnavailable(w, "Preview audit unavailable", nil)
		return
	}
	response.OK(w, result)
}
