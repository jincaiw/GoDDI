package v2handler

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/api/v2contract"
)

// DHCPClass is the v2 DhcpClasses object. matchExpression is an opaque string:
// this build stores and returns it but does not evaluate it (ADR-0017).
type DHCPClass struct {
	Name            string `json:"name"`
	MatchExpression string `json:"matchExpression"`
	Priority        int    `json:"priority"`
	ID              string `json:"id"`
	Revision        string `json:"revision"`
}

// DHCPClassPage is the GET /api/v2/dhcp/classes response.
type DHCPClassPage struct {
	Items      []DHCPClass `json:"items"`
	NextCursor *string     `json:"nextCursor"`
}

func classDB() (*sql.DB, bool) {
	if handler.DHCPServices == nil || handler.DHCPServices.DB == nil {
		return nil, false
	}
	return handler.DHCPServices.DB, true
}

// ListDHCPClasses handles GET /api/v2/dhcp/classes.
func ListDHCPClasses(w http.ResponseWriter, r *http.Request) {
	db, ok := classDB()
	if !ok {
		writeV2Error(w, http.StatusServiceUnavailable, "DHCP services are not initialized")
		return
	}
	page, pageSize := responsePage(r)
	rows, err := db.Query(`
		SELECT id, name, match_expression, priority, revision
		FROM dhcp_classes ORDER BY priority DESC, name LIMIT ? OFFSET ?`,
		pageSize, (page-1)*pageSize)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "listing DHCP classes failed")
		return
	}
	defer rows.Close()
	items := make([]DHCPClass, 0, pageSize)
	for rows.Next() {
		var c DHCPClass
		var revision int64
		if err := rows.Scan(&c.ID, &c.Name, &c.MatchExpression, &c.Priority, &revision); err != nil {
			writeV2Error(w, http.StatusInternalServerError, "reading a DHCP class failed")
			return
		}
		if _, err := uuid.Parse(c.ID); err != nil {
			continue
		}
		c.Revision = strconv.FormatInt(revision, 10)
		items = append(items, c)
	}
	if err := rows.Err(); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading DHCP classes failed")
		return
	}
	var next *string
	if len(items) == pageSize {
		c := strconv.Itoa(page + 1)
		next = &c
	}
	writeV2JSON(w, http.StatusOK, DHCPClassPage{Items: items, NextCursor: next})
}

// GetDHCPClass handles GET /api/v2/dhcp/classes/{id}.
func GetDHCPClass(w http.ResponseWriter, r *http.Request) {
	r = captureDraftDigest(r)
	db, ok := classDB()
	if !ok {
		writeV2Error(w, http.StatusServiceUnavailable, "DHCP services are not initialized")
		return
	}
	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "class id must be a UUID")
		return
	}
	var c DHCPClass
	var revision int64
	err := db.QueryRow(`
		SELECT id, name, match_expression, priority, revision
		FROM dhcp_classes WHERE id = ?`, id).
		Scan(&c.ID, &c.Name, &c.MatchExpression, &c.Priority, &revision)
	if err == sql.ErrNoRows {
		writeV2Error(w, http.StatusNotFound, "no DHCP class with that id")
		return
	}
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading the DHCP class failed")
		return
	}
	c.Revision = strconv.FormatInt(revision, 10)
	writeV2JSON(w, http.StatusOK, c)
}

// classInput is the DhcpClassesWrite body.
type classInput struct {
	Name            string `json:"name"`
	MatchExpression string `json:"matchExpression"`
	Priority        *int   `json:"priority"`
}

// validateClassInput refuses at write what cannot be represented faithfully.
// An empty matchExpression is a class that matches nothing; storing it would
// create a definition whose meaning is a lie.
func validateClassInput(body classInput) (string, *v2contract.FieldError) {
	name := strings.TrimSpace(body.Name)
	if name == "" || len(name) > 4096 {
		return "", &v2contract.FieldError{Type: "about:blank", Status: http.StatusBadRequest,
			Code: "VALIDATION_FAILED", Field: "name", Detail: "name must be 1-4096 characters"}
	}
	expr := strings.TrimSpace(body.MatchExpression)
	if expr == "" || len(expr) > 4096 {
		return "", &v2contract.FieldError{Type: "about:blank", Status: http.StatusBadRequest,
			Code: "VALIDATION_FAILED", Field: "matchExpression",
			Detail: "matchExpression must be 1-4096 characters"}
	}
	if body.Priority == nil || *body.Priority < 0 || *body.Priority > 2147483647 {
		return "", &v2contract.FieldError{Type: "about:blank", Status: http.StatusBadRequest,
			Code: "VALIDATION_FAILED", Field: "priority",
			Detail: "priority must be between 0 and 2147483647"}
	}
	return name, nil
}

// CreateDHCPClass handles POST /api/v2/dhcp/classes.
//
// The contract marks this operation draft-write, so the class is appended to the
// draft's change set rather than written to the live table. A class has no
// configver adapter because its matchExpression has no evaluation semantics in
// this build (ADR-0017), so such a draft can be edited and validated but not
// published; refusing at publish is correct, because editing scratch content
// must not imply the change can reach the data plane.
func CreateDHCPClass(w http.ResponseWriter, r *http.Request) {
	r = captureDraftDigest(r)
	var body classInput
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a JSON body is required")
		return
	}
	name, ferr := validateClassInput(body)
	if ferr != nil {
		v2contract.WriteProblem(w, ferr.Problem())
		return
	}
	obj := map[string]any{
		"id": uuid.New().String(), "name": name,
		"matchExpression": strings.TrimSpace(body.MatchExpression),
		"priority":        *body.Priority, "revision": "1",
	}
	CreateInDraft(w, r, "dhcp_class", func() (map[string]any, error) { return obj, nil })
}

// PatchDHCPClass handles PATCH /api/v2/dhcp/classes/{id}.
func PatchDHCPClass(w http.ResponseWriter, r *http.Request) {
	PatchDraft(w, r, "dhcp_class", strings.TrimSpace(chiParam(r, "id")))
}

// DeleteDHCPClass handles DELETE /api/v2/dhcp/classes/{id}.
//
// The contract marks this operation draft-write, so it removes the resource's
// pending change from the draft and leaves the live row alone.
func DeleteDHCPClass(w http.ResponseWriter, r *http.Request) {
	DeleteInDraft(w, r, "dhcp_class", strings.TrimSpace(chiParam(r, "id")))
}
