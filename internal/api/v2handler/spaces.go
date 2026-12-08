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
	r = captureDraftDigest(r)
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

// CreateIPAMSpace handles POST /api/v2/ipam/spaces.
//
// The contract marks this operation draft-write, so the space is appended to the
// draft's change set rather than written to the live table. The id is a fresh
// UUID: SPEC §151 forbids deriving the ownership domain from a site name or VRF
// display name.
func CreateIPAMSpace(w http.ResponseWriter, r *http.Request) {
	r = captureDraftDigest(r)
	var body spaceInput
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a JSON body is required")
		return
	}
	if ferr := validateSpaceInput(body); ferr != nil {
		v2contract.WriteProblem(w, ferr.Problem())
		return
	}
	ids := body.SiteIDs
	if len(ids) == 0 {
		ids = []string{body.SiteID}
	}
	obj := map[string]any{
		"id": uuid.New().String(), "siteId": body.SiteID,
		"name": strings.TrimSpace(body.Name), "vrf": strings.TrimSpace(body.VRF),
		"revision": "1", "siteIds": ids,
	}
	CreateInDraft(w, r, "ipam_space", func() (map[string]any, error) { return obj, nil })
}

// PatchIPAMSpace handles PATCH /api/v2/ipam/spaces/{id}.
func PatchIPAMSpace(w http.ResponseWriter, r *http.Request) {
	PatchDraft(w, r, "ipam_space", strings.TrimSpace(chiParam(r, "id")))
}

// DeleteIPAMSpace handles DELETE /api/v2/ipam/spaces/{id}.
//
// The contract marks this operation draft-write, so it removes the resource's
// pending change from the draft and leaves the live row alone.
func DeleteIPAMSpace(w http.ResponseWriter, r *http.Request) {
	DeleteInDraft(w, r, "ipam_space", strings.TrimSpace(chiParam(r, "id")))
}
