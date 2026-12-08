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

// IpamSpace is the v2 IpamSpaces object. A row with a NULL site_id or vrf was
// written by v1 and is skipped rather than reported with invented values.
type IpamSpace struct {
	SiteID   string   `json:"siteId"`
	Name     string   `json:"name"`
	VRF      string   `json:"vrf"`
	ID       string   `json:"id"`
	Revision string   `json:"revision"`
	SiteIDs  []string `json:"siteIds,omitempty"`
}

// IpamSpacePage is the GET /api/v2/ipam/spaces response.
type IpamSpacePage struct {
	Items      []IpamSpace `json:"items"`
	NextCursor *string     `json:"nextCursor"`
}

func spaceDBV2() (*sql.DB, bool) {
	if handler.IPAMServices == nil || handler.IPAMServices.DB == nil {
		return nil, false
	}
	return handler.IPAMServices.DB, true
}

func scanIpamSpace(scanner interface{ Scan(...any) error }) (IpamSpace, bool, error) {
	var s IpamSpace
	var siteID, vrf sql.NullString
	var rev int64
	err := scanner.Scan(&s.ID, &s.Name, &siteID, &vrf, &rev)
	if err != nil {
		return s, false, err
	}
	if !siteID.Valid || !vrf.Valid {
		return s, false, nil // legacy v1 row: no v2 identity to report
	}
	if _, err := uuid.Parse(s.ID); err != nil {
		return s, false, nil
	}
	s.SiteID, s.VRF = siteID.String, vrf.String
	s.Revision = strconv.FormatInt(rev, 10)
	return s, true, nil
}

func loadSpaceSites(db *sql.DB, spaceID string) []string {
	rows, err := db.Query(`SELECT site_id FROM ipam_space_sites WHERE space_id = ? ORDER BY site_id`, spaceID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	return ids
}

// ListIPAMSpaces handles GET /api/v2/ipam/spaces.
func ListIPAMSpaces(w http.ResponseWriter, r *http.Request) {
	db, ok := spaceDBV2()
	if !ok {
		writeV2Error(w, http.StatusServiceUnavailable, "IPAM services are not initialized")
		return
	}
	page, pageSize := responsePage(r)
	rows, err := db.Query(`SELECT id, name, site_id, vrf, revision
		FROM ipam_spaces ORDER BY name LIMIT ? OFFSET ?`, pageSize, (page-1)*pageSize)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "listing IPAM spaces failed")
		return
	}
	defer rows.Close()
	items := make([]IpamSpace, 0, pageSize)
	for rows.Next() {
		s, valid, err := scanIpamSpace(rows)
		if err != nil {
			writeV2Error(w, http.StatusInternalServerError, "reading an IPAM space failed")
			return
		}
		if !valid {
			continue
		}
		s.SiteIDs = loadSpaceSites(db, s.ID)
		items = append(items, s)
	}
	if err := rows.Err(); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading IPAM spaces failed")
		return
	}
	var next *string
	if len(items) == pageSize {
		c := strconv.Itoa(page + 1)
		next = &c
	}
	writeV2JSON(w, http.StatusOK, IpamSpacePage{Items: items, NextCursor: next})
}

// GetIPAMSpace handles GET /api/v2/ipam/spaces/{id}.
func GetIPAMSpace(w http.ResponseWriter, r *http.Request) {
	db, ok := spaceDBV2()
	if !ok {
		writeV2Error(w, http.StatusServiceUnavailable, "IPAM services are not initialized")
		return
	}
	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "space id must be a UUID")
		return
	}
	s, valid, err := scanIpamSpace(db.QueryRow(`SELECT id, name, site_id, vrf, revision
		FROM ipam_spaces WHERE id = ?`, id))
	if err == sql.ErrNoRows {
		writeV2Error(w, http.StatusNotFound, "no IPAM space with that id")
		return
	}
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading the IPAM space failed")
		return
	}
	if !valid {
		writeV2Error(w, http.StatusNotFound, "the space exists but has no v2 identity")
		return
	}
	s.SiteIDs = loadSpaceSites(db, s.ID)
	writeV2JSON(w, http.StatusOK, s)
}

type spaceInput struct {
	SiteID  string   `json:"siteId"`
	Name    string   `json:"name"`
	VRF     string   `json:"vrf"`
	SiteIDs []string `json:"siteIds,omitempty"`
}

func validateSpaceInput(b spaceInput) *v2contract.FieldError {
	if _, err := uuid.Parse(b.SiteID); err != nil {
		return &v2contract.FieldError{Type: "about:blank", Status: http.StatusBadRequest,
			Code: "VALIDATION_FAILED", Field: "siteId", Detail: "siteId must be a UUID"}
	}
	if strings.TrimSpace(b.Name) == "" || len(b.Name) > 4096 {
		return &v2contract.FieldError{Type: "about:blank", Status: http.StatusBadRequest,
			Code: "VALIDATION_FAILED", Field: "name", Detail: "name must be 1-4096 characters"}
	}
	if strings.TrimSpace(b.VRF) == "" || len(b.VRF) > 4096 {
		return &v2contract.FieldError{Type: "about:blank", Status: http.StatusBadRequest,
			Code: "VALIDATION_FAILED", Field: "vrf", Detail: "vrf must be 1-4096 characters"}
	}
	if len(b.SiteIDs) > 1000 {
		return &v2contract.FieldError{Type: "about:blank", Status: http.StatusBadRequest,
			Code: "VALIDATION_FAILED", Field: "siteIds", Detail: "siteIds allows at most 1000 entries"}
	}
	seen := map[string]bool{}
	for _, id := range b.SiteIDs {
		if _, err := uuid.Parse(id); err != nil {
			return &v2contract.FieldError{Type: "about:blank", Status: http.StatusBadRequest,
				Code: "VALIDATION_FAILED", Field: "siteIds", Detail: "each siteId must be a UUID"}
		}
		if seen[id] {
			return &v2contract.FieldError{Type: "about:blank", Status: http.StatusBadRequest,
				Code: "VALIDATION_FAILED", Field: "siteIds", Detail: "siteIds must be unique"}
		}
		seen[id] = true
	}
	if len(b.SiteIDs) > 0 && !seen[b.SiteID] {
		return &v2contract.FieldError{Type: "about:blank", Status: http.StatusBadRequest,
			Code: "VALIDATION_FAILED", Field: "siteIds",
			Detail: "siteIds must include the primary siteId"}
	}
	return nil
}

func writeSpaceSites(db *sql.DB, spaceID string, ids []string) error {
	if _, err := db.Exec(`DELETE FROM ipam_space_sites WHERE space_id = ?`, spaceID); err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := db.Exec(`INSERT INTO ipam_space_sites (space_id, site_id) VALUES (?, ?)`,
			spaceID, id); err != nil {
			return err
		}
	}
	return nil
}

// CreateIPAMSpace handles POST /api/v2/ipam/spaces.
func CreateIPAMSpace(w http.ResponseWriter, r *http.Request) {
	key, err := v2contract.IdempotencyKey(r)
	if err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	db, ok := spaceDBV2()
	if !ok {
		writeV2Error(w, http.StatusServiceUnavailable, "IPAM services are not initialized")
		return
	}
	scope := "post-ipam-spaces"
	digest := requestDigest(r)
	if prior, err := findIdempotent(db, scope, key, digest); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	} else if prior != nil {
		replayStoredMutation(w, prior)
		return
	}
	var body spaceInput
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a JSON body is required")
		return
	}
	if ferr := validateSpaceInput(body); ferr != nil {
		v2contract.WriteProblem(w, ferr.Problem())
		return
	}
	// The id is a fresh UUID: SPEC §151 forbids deriving the ownership domain
	// from a site name or VRF display name.
	id := uuid.New().String()
	tx, err := db.Begin()
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "starting the space write failed")
		return
	}
	if _, err := tx.Exec(`INSERT INTO ipam_spaces (id, name, site_id, vrf, revision, created_at, updated_at)
		VALUES (?, ?, ?, ?, 1, datetime('now'), datetime('now'))`,
		id, strings.TrimSpace(body.Name), body.SiteID, strings.TrimSpace(body.VRF)); err != nil {
		_ = tx.Rollback()
		if strings.Contains(err.Error(), "UNIQUE") {
			writeV2Error(w, http.StatusConflict, "a space with that name already exists")
			return
		}
		writeV2Error(w, http.StatusInternalServerError, "creating the space failed")
		return
	}
	ids := body.SiteIDs
	if len(ids) == 0 {
		ids = []string{body.SiteID}
	}
	for _, sid := range ids {
		if _, err := tx.Exec(`INSERT INTO ipam_space_sites (space_id, site_id) VALUES (?, ?)`,
			id, sid); err != nil {
			_ = tx.Rollback()
			writeV2Error(w, http.StatusInternalServerError, "recording the site set failed")
			return
		}
	}
	if err := tx.Commit(); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "committing the space failed")
		return
	}
	s := IpamSpace{SiteID: body.SiteID, Name: strings.TrimSpace(body.Name),
		VRF: strings.TrimSpace(body.VRF), ID: id, Revision: "1", SiteIDs: ids}
	payload, err := json.Marshal(s)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "encoding the space failed")
		return
	}
	if err := saveIdempotent(db, scope, key, digest, http.StatusCreated, payload); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	writeV2JSON(w, http.StatusCreated, s)
}

// PatchIPAMSpace handles PATCH /api/v2/ipam/spaces/{id}.
func PatchIPAMSpace(w http.ResponseWriter, r *http.Request) {
	db, ok := spaceDBV2()
	if !ok {
		writeV2Error(w, http.StatusServiceUnavailable, "IPAM services are not initialized")
		return
	}
	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "space id must be a UUID")
		return
	}
	var body spaceInput
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a JSON body is required")
		return
	}
	cur, valid, err := scanIpamSpace(db.QueryRow(`SELECT id, name, site_id, vrf, revision
		FROM ipam_spaces WHERE id = ?`, id))
	if err == sql.ErrNoRows || (err == nil && !valid) {
		writeV2Error(w, http.StatusNotFound, "no IPAM space with that id")
		return
	}
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading the space failed")
		return
	}
	// PATCH is top-level partial: omitted fields keep their value.
	if body.SiteID != "" {
		cur.SiteID = body.SiteID
	}
	if strings.TrimSpace(body.Name) != "" {
		cur.Name = strings.TrimSpace(body.Name)
	}
	if strings.TrimSpace(body.VRF) != "" {
		cur.VRF = strings.TrimSpace(body.VRF)
	}
	if ferr := validateSpaceInput(spaceInput{
		SiteID: cur.SiteID, Name: cur.Name, VRF: cur.VRF, SiteIDs: body.SiteIDs,
	}); ferr != nil {
		v2contract.WriteProblem(w, ferr.Problem())
		return
	}
	rev, _ := strconv.ParseInt(cur.Revision, 10, 64)
	if _, err := db.Exec(`UPDATE ipam_spaces SET name = ?, site_id = ?, vrf = ?,
		revision = ?, updated_at = datetime('now') WHERE id = ?`,
		cur.Name, cur.SiteID, cur.VRF, rev+1, id); err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			writeV2Error(w, http.StatusConflict, "a space with that name already exists")
			return
		}
		writeV2Error(w, http.StatusInternalServerError, "updating the space failed")
		return
	}
	if body.SiteIDs != nil {
		if err := writeSpaceSites(db, id, body.SiteIDs); err != nil {
			writeV2Error(w, http.StatusInternalServerError, "updating the site set failed")
			return
		}
	}
	cur.Revision = strconv.FormatInt(rev+1, 10)
	cur.SiteIDs = loadSpaceSites(db, id)
	writeV2JSON(w, http.StatusOK, cur)
}

// DeleteIPAMSpace handles DELETE /api/v2/ipam/spaces/{id}.
func DeleteIPAMSpace(w http.ResponseWriter, r *http.Request) {
	db, ok := spaceDBV2()
	if !ok {
		writeV2Error(w, http.StatusServiceUnavailable, "IPAM services are not initialized")
		return
	}
	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "space id must be a UUID")
		return
	}
	res, err := db.Exec(`DELETE FROM ipam_spaces WHERE id = ?`, id)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "deleting the space failed")
		return
	}
	if affected, err := res.RowsAffected(); err == nil && affected == 0 {
		writeV2Error(w, http.StatusNotFound, "no IPAM space with that id")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
