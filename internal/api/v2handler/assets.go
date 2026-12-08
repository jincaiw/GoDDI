package v2handler

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/api/v2contract"
)

// IpamAsset is the v2 IpamAssets object.
type IpamAsset struct {
	Name        string `json:"name"`
	MAC         string `json:"mac,omitempty"`
	Description string `json:"description,omitempty"`
	SiteID      string `json:"siteId,omitempty"`
	ID          string `json:"id"`
	Revision    string `json:"revision"`
}

type IpamAssetPage struct {
	Items      []IpamAsset `json:"items"`
	NextCursor *string     `json:"nextCursor"`
}

func assetDBV2() (*sql.DB, bool) {
	if handler.IPAMServices == nil || handler.IPAMServices.DB == nil {
		return nil, false
	}
	return handler.IPAMServices.DB, true
}

func scanIpamAsset(scanner interface{ Scan(...any) error }) (IpamAsset, error) {
	var a IpamAsset
	var mac, desc, site sql.NullString
	var rev int64
	if err := scanner.Scan(&a.ID, &a.Name, &mac, &desc, &site, &rev); err != nil {
		return a, err
	}
	if mac.Valid {
		a.MAC = mac.String
	}
	if desc.Valid {
		a.Description = desc.String
	}
	if site.Valid {
		a.SiteID = site.String
	}
	a.Revision = strconv.FormatInt(rev, 10)
	return a, nil
}

// ListIPAMAssets handles GET /api/v2/ipam/assets.
func ListIPAMAssets(w http.ResponseWriter, r *http.Request) {
	db, ok := assetDBV2()
	if !ok {
		writeV2Error(w, http.StatusServiceUnavailable, "IPAM services are not initialized")
		return
	}
	page, pageSize := responsePage(r)
	rows, err := db.Query(`SELECT id, name, mac, description, site_id, revision
		FROM ipam_assets ORDER BY name LIMIT ? OFFSET ?`, pageSize, (page-1)*pageSize)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "listing IPAM assets failed")
		return
	}
	defer rows.Close()
	items := make([]IpamAsset, 0, pageSize)
	for rows.Next() {
		a, err := scanIpamAsset(rows)
		if err != nil {
			writeV2Error(w, http.StatusInternalServerError, "reading an IPAM asset failed")
			return
		}
		if _, err := uuid.Parse(a.ID); err != nil {
			continue
		}
		items = append(items, a)
	}
	if err := rows.Err(); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading IPAM assets failed")
		return
	}
	var next *string
	if len(items) == pageSize {
		c := strconv.Itoa(page + 1)
		next = &c
	}
	writeV2JSON(w, http.StatusOK, IpamAssetPage{Items: items, NextCursor: next})
}

// GetIPAMAsset handles GET /api/v2/ipam/assets/{id}.
func GetIPAMAsset(w http.ResponseWriter, r *http.Request) {
	db, ok := assetDBV2()
	if !ok {
		writeV2Error(w, http.StatusServiceUnavailable, "IPAM services are not initialized")
		return
	}
	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "asset id must be a UUID")
		return
	}
	a, err := scanIpamAsset(db.QueryRow(`SELECT id, name, mac, description, site_id, revision
		FROM ipam_assets WHERE id = ?`, id))
	if err == sql.ErrNoRows {
		writeV2Error(w, http.StatusNotFound, "no IPAM asset with that id")
		return
	}
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading the IPAM asset failed")
		return
	}
	setResourceETag(w, a.Revision)
	writeV2JSON(w, http.StatusOK, a)
}

type assetInput struct {
	Name        string `json:"name"`
	MAC         string `json:"mac"`
	Description string `json:"description"`
	SiteID      string `json:"siteId"`
}

// macPattern is the common colon-separated EUI-48/EUI-64 form. A MAC is
// optional; when present, a value that cannot be a hardware address is refused
// rather than stored as a misleading identifier.
var macPattern = regexp.MustCompile(`^([0-9A-Fa-f]{2}:){5,7}[0-9A-Fa-f]{2}$`)

func validateAssetInput(b assetInput) *v2contract.FieldError {
	if strings.TrimSpace(b.Name) == "" || len(b.Name) > 4096 {
		return &v2contract.FieldError{Type: "about:blank", Status: http.StatusBadRequest,
			Code: "VALIDATION_FAILED", Field: "name", Detail: "name must be 1-4096 characters"}
	}
	if b.MAC != "" && (len(b.MAC) > 4096 || !macPattern.MatchString(b.MAC)) {
		return &v2contract.FieldError{Type: "about:blank", Status: http.StatusBadRequest,
			Code: "VALIDATION_FAILED", Field: "mac", Detail: "mac must be a colon-separated EUI address"}
	}
	if len(b.Description) > 4096 {
		return &v2contract.FieldError{Type: "about:blank", Status: http.StatusBadRequest,
			Code: "VALIDATION_FAILED", Field: "description", Detail: "description exceeds 4096 characters"}
	}
	if b.SiteID != "" {
		if _, err := uuid.Parse(b.SiteID); err != nil {
			return &v2contract.FieldError{Type: "about:blank", Status: http.StatusBadRequest,
				Code: "VALIDATION_FAILED", Field: "siteId", Detail: "siteId must be a UUID"}
		}
	}
	return nil
}

func assetNull(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// CreateIPAMAsset handles POST /api/v2/ipam/assets.
func CreateIPAMAsset(w http.ResponseWriter, r *http.Request) {
	key, err := v2contract.IdempotencyKey(r)
	if err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	db, ok := assetDBV2()
	if !ok {
		writeV2Error(w, http.StatusServiceUnavailable, "IPAM services are not initialized")
		return
	}
	scope := "post-ipam-assets"
	digest := requestDigest(r)
	if prior, err := findIdempotent(db, boundScope(r, scope), key, digest); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	} else if prior != nil {
		replayStoredMutation(w, prior)
		return
	}
	var body assetInput
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a JSON body is required")
		return
	}
	if ferr := validateAssetInput(body); ferr != nil {
		v2contract.WriteProblem(w, ferr.Problem())
		return
	}
	id := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO ipam_assets (id, name, mac, description, site_id, revision)
		VALUES (?, ?, ?, ?, ?, 1)`, id, strings.TrimSpace(body.Name),
		assetNull(body.MAC), assetNull(body.Description), assetNull(body.SiteID)); err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			writeV2Error(w, http.StatusConflict, "an asset with that name already exists")
			return
		}
		writeV2Error(w, http.StatusInternalServerError, "creating the asset failed")
		return
	}
	a := IpamAsset{Name: strings.TrimSpace(body.Name), MAC: body.MAC,
		Description: body.Description, SiteID: body.SiteID, ID: id, Revision: "1"}
	payload, _ := json.Marshal(a)
	if err := saveIdempotent(db, boundScope(r, scope), key, digest, http.StatusCreated, payload); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	writeV2JSON(w, http.StatusCreated, a)
}

// PatchIPAMAsset handles PATCH /api/v2/ipam/assets/{id}.
func PatchIPAMAsset(w http.ResponseWriter, r *http.Request) {
	db, ok := assetDBV2()
	if !ok {
		writeV2Error(w, http.StatusServiceUnavailable, "IPAM services are not initialized")
		return
	}
	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "asset id must be a UUID")
		return
	}
	var body assetInput
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a JSON body is required")
		return
	}
	cur, err := scanIpamAsset(db.QueryRow(`SELECT id, name, mac, description, site_id, revision
		FROM ipam_assets WHERE id = ?`, id))
	if err == sql.ErrNoRows {
		writeV2Error(w, http.StatusNotFound, "no IPAM asset with that id")
		return
	}
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading the asset failed")
		return
	}
	// The contract declares this a non-draft mutation with a resource If-Match.
	// Checking the named revision is what stops two writers from silently
	// overwriting each other.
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
	if strings.TrimSpace(body.Name) != "" {
		cur.Name = strings.TrimSpace(body.Name)
	}
	if body.MAC != "" {
		cur.MAC = body.MAC
	}
	if body.Description != "" {
		cur.Description = body.Description
	}
	if body.SiteID != "" {
		cur.SiteID = body.SiteID
	}
	if ferr := validateAssetInput(assetInput{Name: cur.Name, MAC: cur.MAC,
		Description: cur.Description, SiteID: cur.SiteID}); ferr != nil {
		v2contract.WriteProblem(w, ferr.Problem())
		return
	}
	rev, _ := strconv.ParseInt(cur.Revision, 10, 64)
	if _, err := db.Exec(`UPDATE ipam_assets SET name = ?, mac = ?, description = ?,
		site_id = ?, revision = ?, updated_at = datetime('now') WHERE id = ?`,
		cur.Name, assetNull(cur.MAC), assetNull(cur.Description), assetNull(cur.SiteID),
		rev+1, id); err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			writeV2Error(w, http.StatusConflict, "an asset with that name already exists")
			return
		}
		writeV2Error(w, http.StatusInternalServerError, "updating the asset failed")
		return
	}
	cur.Revision = strconv.FormatInt(rev+1, 10)
	setResourceETag(w, cur.Revision)
	writeV2JSON(w, http.StatusOK, cur)
}

// DeleteIPAMAsset handles DELETE /api/v2/ipam/assets/{id}.
func DeleteIPAMAsset(w http.ResponseWriter, r *http.Request) {
	db, ok := assetDBV2()
	if !ok {
		writeV2Error(w, http.StatusServiceUnavailable, "IPAM services are not initialized")
		return
	}
	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "asset id must be a UUID")
		return
	}
	wantRev, ferr := v2contract.ParseResourceIfMatch(r)
	if ferr != nil {
		v2contract.WriteProblem(w, mustV2Problem(ferr))
		return
	}
	var curRev int64
	err := db.QueryRow(`SELECT revision FROM ipam_assets WHERE id = ?`, id).Scan(&curRev)
	if err == sql.ErrNoRows {
		writeV2Error(w, http.StatusNotFound, "no IPAM asset with that id")
		return
	}
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading the asset failed")
		return
	}
	if wantRev != curRev {
		v2contract.WriteProblem(w, mustV2Problem(v2contract.CASMismatch()))
		return
	}
	res, err := db.Exec(`DELETE FROM ipam_assets WHERE id = ?`, id)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "deleting the asset failed")
		return
	}
	if affected, err := res.RowsAffected(); err == nil && affected == 0 {
		writeV2Error(w, http.StatusNotFound, "no IPAM asset with that id")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
