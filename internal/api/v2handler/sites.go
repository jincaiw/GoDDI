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

// IpamSite is the v2 IpamSites object.
type IpamSite struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	ID          string `json:"id"`
	Revision    string `json:"revision"`
}

type IpamSitePage struct {
	Items      []IpamSite `json:"items"`
	NextCursor *string    `json:"nextCursor"`
}

// empty optional strings are stored as NULL so a v2 read cannot tell a value
// that was never set from one that was explicitly emptied by a different path.
func siteNullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func siteDBV2() (*sql.DB, bool) {
	if handler.IPAMServices == nil || handler.IPAMServices.DB == nil {
		return nil, false
	}
	return handler.IPAMServices.DB, true
}

func scanIpamSite(scanner interface{ Scan(...any) error }) (IpamSite, error) {
	var s IpamSite
	var desc sql.NullString
	var rev int64
	if err := scanner.Scan(&s.ID, &s.Name, &desc, &rev); err != nil {
		return s, err
	}
	if desc.Valid {
		s.Description = desc.String
	}
	s.Revision = strconv.FormatInt(rev, 10)
	return s, nil
}

// ListIPAMSites handles GET /api/v2/ipam/sites.
func ListIPAMSites(w http.ResponseWriter, r *http.Request) {
	db, ok := siteDBV2()
	if !ok {
		writeV2Error(w, http.StatusServiceUnavailable, "IPAM services are not initialized")
		return
	}
	page, pageSize := responsePage(r)
	rows, err := db.Query(`SELECT id, name, description, revision
		FROM ipam_sites ORDER BY name LIMIT ? OFFSET ?`, pageSize, (page-1)*pageSize)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "listing IPAM sites failed")
		return
	}
	defer rows.Close()
	items := make([]IpamSite, 0, pageSize)
	for rows.Next() {
		s, err := scanIpamSite(rows)
		if err != nil {
			writeV2Error(w, http.StatusInternalServerError, "reading an IPAM site failed")
			return
		}
		if _, err := uuid.Parse(s.ID); err != nil {
			continue
		}
		items = append(items, s)
	}
	if err := rows.Err(); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading IPAM sites failed")
		return
	}
	var next *string
	if len(items) == pageSize {
		c := strconv.Itoa(page + 1)
		next = &c
	}
	writeV2JSON(w, http.StatusOK, IpamSitePage{Items: items, NextCursor: next})
}

// GetIPAMSite handles GET /api/v2/ipam/sites/{id}.
func GetIPAMSite(w http.ResponseWriter, r *http.Request) {
	db, ok := siteDBV2()
	if !ok {
		writeV2Error(w, http.StatusServiceUnavailable, "IPAM services are not initialized")
		return
	}
	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "site id must be a UUID")
		return
	}
	s, err := scanIpamSite(db.QueryRow(`SELECT id, name, description, revision
		FROM ipam_sites WHERE id = ?`, id))
	if err == sql.ErrNoRows {
		writeV2Error(w, http.StatusNotFound, "no IPAM site with that id")
		return
	}
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading the IPAM site failed")
		return
	}
	writeV2JSON(w, http.StatusOK, s)
}

type siteInput struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

func validateSiteInput(b siteInput) *v2contract.FieldError {
	if strings.TrimSpace(b.Name) == "" || len(b.Name) > 4096 {
		return &v2contract.FieldError{Type: "about:blank", Status: http.StatusBadRequest,
			Code: "VALIDATION_FAILED", Field: "name", Detail: "name must be 1-4096 characters"}
	}
	if len(b.Description) > 4096 {
		return &v2contract.FieldError{Type: "about:blank", Status: http.StatusBadRequest,
			Code: "VALIDATION_FAILED", Field: "description", Detail: "description exceeds 4096 characters"}
	}
	return nil
}

// CreateIPAMSite handles POST /api/v2/ipam/sites.
func CreateIPAMSite(w http.ResponseWriter, r *http.Request) {
	key, err := v2contract.IdempotencyKey(r)
	if err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	db, ok := siteDBV2()
	if !ok {
		writeV2Error(w, http.StatusServiceUnavailable, "IPAM services are not initialized")
		return
	}
	scope := "post-ipam-sites"
	digest := requestDigest(r)
	if prior, err := findIdempotent(db, scope, key, digest); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	} else if prior != nil {
		replayStoredMutation(w, prior)
		return
	}
	var body siteInput
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a JSON body is required")
		return
	}
	if ferr := validateSiteInput(body); ferr != nil {
		v2contract.WriteProblem(w, ferr.Problem())
		return
	}
	id := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO ipam_sites (id, name, description, revision)
		VALUES (?, ?, ?, 1)`, id, strings.TrimSpace(body.Name), siteNullIfEmpty(body.Description)); err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			writeV2Error(w, http.StatusConflict, "a site with that name already exists")
			return
		}
		writeV2Error(w, http.StatusInternalServerError, "creating the site failed")
		return
	}
	s := IpamSite{Name: strings.TrimSpace(body.Name), Description: body.Description,
		ID: id, Revision: "1"}
	payload, _ := json.Marshal(s)
	if err := saveIdempotent(db, scope, key, digest, http.StatusCreated, payload); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	writeV2JSON(w, http.StatusCreated, s)
}

// PatchIPAMSite handles PATCH /api/v2/ipam/sites/{id}.
func PatchIPAMSite(w http.ResponseWriter, r *http.Request) {
	db, ok := siteDBV2()
	if !ok {
		writeV2Error(w, http.StatusServiceUnavailable, "IPAM services are not initialized")
		return
	}
	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "site id must be a UUID")
		return
	}
	var body siteInput
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a JSON body is required")
		return
	}
	cur, err := scanIpamSite(db.QueryRow(`SELECT id, name, description, revision
		FROM ipam_sites WHERE id = ?`, id))
	if err == sql.ErrNoRows {
		writeV2Error(w, http.StatusNotFound, "no IPAM site with that id")
		return
	}
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading the site failed")
		return
	}
	if strings.TrimSpace(body.Name) != "" {
		cur.Name = strings.TrimSpace(body.Name)
	}
	if body.Description != "" {
		cur.Description = body.Description
	}
	if ferr := validateSiteInput(siteInput{Name: cur.Name, Description: cur.Description}); ferr != nil {
		v2contract.WriteProblem(w, ferr.Problem())
		return
	}
	rev, _ := strconv.ParseInt(cur.Revision, 10, 64)
	if _, err := db.Exec(`UPDATE ipam_sites SET name = ?, description = ?, revision = ?,
		updated_at = datetime('now') WHERE id = ?`,
		cur.Name, siteNullIfEmpty(cur.Description), rev+1, id); err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			writeV2Error(w, http.StatusConflict, "a site with that name already exists")
			return
		}
		writeV2Error(w, http.StatusInternalServerError, "updating the site failed")
		return
	}
	cur.Revision = strconv.FormatInt(rev+1, 10)
	writeV2JSON(w, http.StatusOK, cur)
}

// DeleteIPAMSite handles DELETE /api/v2/ipam/sites/{id}.
func DeleteIPAMSite(w http.ResponseWriter, r *http.Request) {
	db, ok := siteDBV2()
	if !ok {
		writeV2Error(w, http.StatusServiceUnavailable, "IPAM services are not initialized")
		return
	}
	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "site id must be a UUID")
		return
	}
	res, err := db.Exec(`DELETE FROM ipam_sites WHERE id = ?`, id)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "deleting the site failed")
		return
	}
	if affected, err := res.RowsAffected(); err == nil && affected == 0 {
		writeV2Error(w, http.StatusNotFound, "no IPAM site with that id")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
