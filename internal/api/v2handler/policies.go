package v2handler

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/handler"
)

// DNSPolicy is the v2 DnsPolicies object.
type DNSPolicy struct {
	Name     string `json:"name"`
	Pattern  string `json:"pattern"`
	Action   string `json:"action"`
	Priority int    `json:"priority"`
	Enabled  bool   `json:"enabled"`
	ID       string `json:"id"`
	Revision string `json:"revision"`
}

// DNSPolicyList is the GET /api/v2/dns/policies response.
type DNSPolicyList struct {
	Items      []DNSPolicy `json:"items"`
	NextCursor *string     `json:"nextCursor"`
}

// v2PolicyAction maps the product's client-policy action onto the contract's
// enum. "apply_lists" has no contract value and is not guessed: it is a
// compound decision, not one of the four terminal actions.
func v2PolicyAction(action string) string {
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "allow":
		return "allow"
	case "block":
		return "block"
	default:
		return ""
	}
}

// listDNSPolicies is shared by list and detail.
func listDNSPolicies(w http.ResponseWriter, r *http.Request, detailID string) {
	if handler.DNSServices == nil || handler.DNSServices.DB == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "DNS services are not initialized")
		return
	}
	db := handler.DNSServices.DB
	page, pageSize := responsePage(r)
	var where string
	var args []any
	if detailID != "" {
		where = " WHERE id = ?"
		args = append(args, detailID)
	}
	rows, err := db.Query(`
		SELECT id, name, COALESCE(source_cidr, ''), action,
		       COALESCE(priority, 0), COALESCE(enabled, 0)
		FROM dns_client_policies`+where+` ORDER BY priority, name LIMIT ? OFFSET ?`,
		append(args, pageSize, (page-1)*pageSize)...)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "listing DNS policies failed")
		return
	}
	defer rows.Close()
	items := make([]DNSPolicy, 0, pageSize)
	for rows.Next() {
		var p DNSPolicy
		var enabled int
		if err := rows.Scan(&p.ID, &p.Name, &p.Pattern, &p.Action, &p.Priority, &enabled); err != nil {
			writeV2Error(w, http.StatusInternalServerError, "reading a DNS policy failed")
			return
		}
		if _, err := uuid.Parse(p.ID); err != nil {
			continue
		}
		action := v2PolicyAction(p.Action)
		if action == "" {
			continue
		}
		p.Action = action
		p.Enabled = enabled != 0
		p.Revision = "0"
		items = append(items, p)
	}
	if err := rows.Err(); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading DNS policies failed")
		return
	}
	if detailID != "" {
		if len(items) == 0 {
			writeV2Error(w, http.StatusNotFound, "DNS policy not found")
			return
		}
		writeV2JSON(w, http.StatusOK, items[0])
		return
	}
	var next *string
	if len(items) == pageSize {
		c := strconv.Itoa(page + 1)
		next = &c
	}
	writeV2JSON(w, http.StatusOK, DNSPolicyList{Items: items, NextCursor: next})
}

// ListDNSPolicies handles GET /api/v2/dns/policies.
func ListDNSPolicies(w http.ResponseWriter, r *http.Request) {
	r = captureDraftDigest(r)
	listDNSPolicies(w, r, "")
}

// GetDNSPolicy handles GET /api/v2/dns/policies/{id}.
func GetDNSPolicy(w http.ResponseWriter, r *http.Request) {
	r = captureDraftDigest(r)
	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "policy id must be a UUID")
		return
	}
	listDNSPolicies(w, r, id)
}

// CreateDNSPolicy handles POST /api/v2/dns/policies.
//
// It appends a policy to a draft's change set; it does not create a live
// policy. The product's client-policy actions are allow, block and apply_lists;
// apply_lists has no contract value, so it is refused at write time rather
// than stored and later hidden from the v2 read path.
func CreateDNSPolicy(w http.ResponseWriter, r *http.Request) {
	r = captureDraftDigest(r)
	var body struct {
		Name     string `json:"name"`
		Pattern  string `json:"pattern"`
		Action   string `json:"action"`
		Priority int    `json:"priority"`
		Enabled  bool   `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a JSON body is required")
		return
	}
	if strings.TrimSpace(body.Name) == "" || len(body.Name) > 4096 {
		writeV2Error(w, http.StatusBadRequest, "name must be 1-4096 characters")
		return
	}
	if strings.TrimSpace(body.Pattern) == "" || len(body.Pattern) > 4096 {
		writeV2Error(w, http.StatusBadRequest, "pattern must be 1-4096 characters")
		return
	}
	if v2PolicyAction(body.Action) == "" {
		writeV2Error(w, http.StatusBadRequest,
			"action must be allow or block; apply_lists has no v2 representation")
		return
	}
	if body.Priority < 0 || body.Priority > 2147483647 {
		writeV2Error(w, http.StatusBadRequest, "priority is out of range")
		return
	}
	obj := map[string]any{
		"id": uuid.New().String(), "name": body.Name, "pattern": body.Pattern,
		"action": body.Action, "priority": body.Priority, "enabled": body.Enabled,
		"revision": "1",
	}
	CreateInDraft(w, r, "dns_policy", func() (map[string]any, error) { return obj, nil })
}
