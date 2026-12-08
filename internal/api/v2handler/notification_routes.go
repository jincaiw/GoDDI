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

// NotificationRoute is the v2 SystemNotificationRoutes object. enabled is a
// recorded intent, not proof that a message can be delivered (ADR-0019).
type NotificationRoute struct {
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	Destination string `json:"destination"`
	Enabled     bool   `json:"enabled"`
	ID          string `json:"id"`
	Revision    string `json:"revision"`
}

type NotificationRoutePage struct {
	Items      []NotificationRoute `json:"items"`
	NextCursor *string             `json:"nextCursor"`
}

func routeDBV2() (*sql.DB, bool) {
	if handler.SystemServices == nil || handler.SystemServices.DB == nil {
		return nil, false
	}
	return handler.SystemServices.DB, true
}

func scanRoute(scanner interface{ Scan(...any) error }) (NotificationRoute, error) {
	var nr NotificationRoute
	var enabled int
	var rev int64
	if err := scanner.Scan(&nr.ID, &nr.Name, &nr.Kind, &nr.Destination, &enabled, &rev); err != nil {
		return nr, err
	}
	nr.Enabled = enabled != 0
	nr.Revision = strconv.FormatInt(rev, 10)
	return nr, nil
}

func validKind(k string) bool {
	return k == "webhook" || k == "syslog" || k == "email"
}

// ListNotificationRoutes handles GET /api/v2/system/notification-routes.
func ListNotificationRoutes(w http.ResponseWriter, r *http.Request) {
	db, ok := routeDBV2()
	if !ok {
		writeV2Error(w, http.StatusServiceUnavailable, "system services are not initialized")
		return
	}
	page, pageSize := responsePage(r)
	rows, err := db.Query(`SELECT id, name, kind, destination, enabled, revision
		FROM notification_routes ORDER BY name LIMIT ? OFFSET ?`, pageSize, (page-1)*pageSize)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "listing notification routes failed")
		return
	}
	defer rows.Close()
	items := make([]NotificationRoute, 0, pageSize)
	for rows.Next() {
		nr, err := scanRoute(rows)
		if err != nil {
			writeV2Error(w, http.StatusInternalServerError, "reading a notification route failed")
			return
		}
		if _, err := uuid.Parse(nr.ID); err != nil {
			continue
		}
		items = append(items, nr)
	}
	if err := rows.Err(); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading notification routes failed")
		return
	}
	var next *string
	if len(items) == pageSize {
		c := strconv.Itoa(page + 1)
		next = &c
	}
	writeV2JSON(w, http.StatusOK, NotificationRoutePage{Items: items, NextCursor: next})
}

// GetNotificationRoute handles GET /api/v2/system/notification-routes/{id}.
func GetNotificationRoute(w http.ResponseWriter, r *http.Request) {
	db, ok := routeDBV2()
	if !ok {
		writeV2Error(w, http.StatusServiceUnavailable, "system services are not initialized")
		return
	}
	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "route id must be a UUID")
		return
	}
	nr, err := scanRoute(db.QueryRow(`SELECT id, name, kind, destination, enabled, revision
		FROM notification_routes WHERE id = ?`, id))
	if err == sql.ErrNoRows {
		writeV2Error(w, http.StatusNotFound, "no notification route with that id")
		return
	}
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading the notification route failed")
		return
	}
	setResourceETag(w, nr.Revision)
	writeV2JSON(w, http.StatusOK, nr)
}

type routeInput struct {
	Name        *string `json:"name"`
	Kind        *string `json:"kind"`
	Destination *string `json:"destination"`
	Enabled     *bool   `json:"enabled"`
}

func routeFieldError(field, detail string) *v2contract.FieldError {
	return &v2contract.FieldError{Type: "about:blank", Status: http.StatusBadRequest,
		Code: "VALIDATION_FAILED", Field: field, Detail: detail}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// CreateNotificationRoute handles POST /api/v2/system/notification-routes.
func CreateNotificationRoute(w http.ResponseWriter, r *http.Request) {
	key, err := v2contract.IdempotencyKey(r)
	if err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	db, ok := routeDBV2()
	if !ok {
		writeV2Error(w, http.StatusServiceUnavailable, "system services are not initialized")
		return
	}
	scope := "post-system-notification-routes"
	digest := requestDigest(r)
	if prior, err := findIdempotent(db, boundScope(r, scope), key, digest); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	} else if prior != nil {
		replayStoredMutation(w, prior)
		return
	}
	var body routeInput
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a JSON body is required")
		return
	}
	if body.Name == nil || strings.TrimSpace(*body.Name) == "" || len(*body.Name) > 4096 {
		v2contract.WriteProblem(w, routeFieldError("name", "name must be 1-4096 characters").Problem())
		return
	}
	if body.Kind == nil || !validKind(*body.Kind) {
		v2contract.WriteProblem(w, routeFieldError("kind", "kind must be webhook, syslog or email").Problem())
		return
	}
	if body.Destination == nil || strings.TrimSpace(*body.Destination) == "" ||
		len(*body.Destination) > 4096 {
		v2contract.WriteProblem(w, routeFieldError("destination",
			"destination must be 1-4096 characters").Problem())
		return
	}
	if body.Enabled == nil {
		v2contract.WriteProblem(w, routeFieldError("enabled", "enabled is required").Problem())
		return
	}
	id := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO notification_routes
		(id, name, kind, destination, enabled, revision) VALUES (?, ?, ?, ?, ?, 1)`,
		id, strings.TrimSpace(*body.Name), *body.Kind, strings.TrimSpace(*body.Destination),
		boolInt(*body.Enabled)); err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			writeV2Error(w, http.StatusConflict, "a route with that name already exists")
			return
		}
		writeV2Error(w, http.StatusInternalServerError, "creating the notification route failed")
		return
	}
	nr := NotificationRoute{Name: strings.TrimSpace(*body.Name), Kind: *body.Kind,
		Destination: strings.TrimSpace(*body.Destination), Enabled: *body.Enabled,
		ID: id, Revision: "1"}
	payload, _ := json.Marshal(nr)
	if err := saveIdempotent(db, boundScope(r, scope), key, digest, http.StatusCreated, payload); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	writeV2JSON(w, http.StatusCreated, nr)
}

// PatchNotificationRoute handles PATCH /api/v2/system/notification-routes/{id}.
//
// The patch schema has minProperties 1, so an empty body is refused.
func PatchNotificationRoute(w http.ResponseWriter, r *http.Request) {
	db, ok := routeDBV2()
	if !ok {
		writeV2Error(w, http.StatusServiceUnavailable, "system services are not initialized")
		return
	}
	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "route id must be a UUID")
		return
	}
	var body routeInput
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a JSON body is required")
		return
	}
	if body.Name == nil && body.Kind == nil && body.Destination == nil && body.Enabled == nil {
		v2contract.WriteProblem(w, routeFieldError("body", "at least one field is required").Problem())
		return
	}
	cur, err := scanRoute(db.QueryRow(`SELECT id, name, kind, destination, enabled, revision
		FROM notification_routes WHERE id = ?`, id))
	if err == sql.ErrNoRows {
		writeV2Error(w, http.StatusNotFound, "no notification route with that id")
		return
	}
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading the route failed")
		return
	}
	// A non-draft mutation carries the resource If-Match; comparing it is what
	// prevents a silent overwrite of another writer's change.
	wantRev, ferr := v2contract.ParseResourceIfMatch(r)
	if ferr != nil {
		v2contract.WriteProblem(w, mustV2Problem(ferr))
		return
	}
	curRev, _ := strconv.ParseInt(cur.Revision, 10, 64)
	if wantRev != curRev {
		v2contract.WriteProblem(w, mustV2Problem(v2contract.CASMismatch()))
		return
	}
	if body.Name != nil {
		if strings.TrimSpace(*body.Name) == "" || len(*body.Name) > 4096 {
			v2contract.WriteProblem(w, routeFieldError("name", "name must be 1-4096 characters").Problem())
			return
		}
		cur.Name = strings.TrimSpace(*body.Name)
	}
	if body.Kind != nil {
		if !validKind(*body.Kind) {
			v2contract.WriteProblem(w, routeFieldError("kind", "kind must be webhook, syslog or email").Problem())
			return
		}
		cur.Kind = *body.Kind
	}
	if body.Destination != nil {
		if strings.TrimSpace(*body.Destination) == "" || len(*body.Destination) > 4096 {
			v2contract.WriteProblem(w, routeFieldError("destination",
				"destination must be 1-4096 characters").Problem())
			return
		}
		cur.Destination = strings.TrimSpace(*body.Destination)
	}
	if body.Enabled != nil {
		cur.Enabled = *body.Enabled
	}
	rev, _ := strconv.ParseInt(cur.Revision, 10, 64)
	if _, err := db.Exec(`UPDATE notification_routes SET name = ?, kind = ?, destination = ?,
		enabled = ?, revision = ?, updated_at = datetime('now') WHERE id = ?`,
		cur.Name, cur.Kind, cur.Destination, boolInt(cur.Enabled), rev+1, id); err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			writeV2Error(w, http.StatusConflict, "a route with that name already exists")
			return
		}
		writeV2Error(w, http.StatusInternalServerError, "updating the route failed")
		return
	}
	cur.Revision = strconv.FormatInt(rev+1, 10)
	setResourceETag(w, cur.Revision)
	writeV2JSON(w, http.StatusOK, cur)
}

// DeleteNotificationRoute handles DELETE /api/v2/system/notification-routes/{id}.
func DeleteNotificationRoute(w http.ResponseWriter, r *http.Request) {
	db, ok := routeDBV2()
	if !ok {
		writeV2Error(w, http.StatusServiceUnavailable, "system services are not initialized")
		return
	}
	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "route id must be a UUID")
		return
	}
	wantRev, ferr := v2contract.ParseResourceIfMatch(r)
	if ferr != nil {
		v2contract.WriteProblem(w, mustV2Problem(ferr))
		return
	}
	var curRev int64
	err := db.QueryRow(`SELECT revision FROM notification_routes WHERE id = ?`, id).Scan(&curRev)
	if err == sql.ErrNoRows {
		writeV2Error(w, http.StatusNotFound, "no notification route with that id")
		return
	}
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading the route failed")
		return
	}
	if wantRev != curRev {
		v2contract.WriteProblem(w, mustV2Problem(v2contract.CASMismatch()))
		return
	}
	res, err := db.Exec(`DELETE FROM notification_routes WHERE id = ?`, id)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "deleting the route failed")
		return
	}
	if affected, err := res.RowsAffected(); err == nil && affected == 0 {
		writeV2Error(w, http.StatusNotFound, "no notification route with that id")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
