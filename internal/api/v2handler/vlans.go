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

// IpamVlan is the v2 IpamVlans object.
type IpamVlan struct {
	SiteID   string `json:"siteId"`
	SpaceID  string `json:"spaceId"`
	Number   int    `json:"number"`
	Name     string `json:"name"`
	ID       string `json:"id"`
	Revision string `json:"revision"`
}

type IpamVlanPage struct {
	Items      []IpamVlan `json:"items"`
	NextCursor *string    `json:"nextCursor"`
}

func vlanDBV2() (*sql.DB, bool) {
	if handler.IPAMServices == nil || handler.IPAMServices.DB == nil {
		return nil, false
	}
	return handler.IPAMServices.DB, true
}

func scanIpamVlan(scanner interface{ Scan(...any) error }) (IpamVlan, error) {
	var v IpamVlan
	var rev int64
	if err := scanner.Scan(&v.ID, &v.SiteID, &v.SpaceID, &v.Number, &v.Name, &rev); err != nil {
		return v, err
	}
	v.Revision = strconv.FormatInt(rev, 10)
	return v, nil
}

// ListIPAMVlans handles GET /api/v2/ipam/vlans.
func ListIPAMVlans(w http.ResponseWriter, r *http.Request) {
	db, ok := vlanDBV2()
	if !ok {
		writeV2Error(w, http.StatusServiceUnavailable, "IPAM services are not initialized")
		return
	}
	page, pageSize := responsePage(r)
	rows, err := db.Query(`SELECT id, site_id, space_id, number, name, revision
		FROM ipam_vlans ORDER BY space_id, number LIMIT ? OFFSET ?`,
		pageSize, (page-1)*pageSize)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "listing IPAM VLANs failed")
		return
	}
	defer rows.Close()
	items := make([]IpamVlan, 0, pageSize)
	for rows.Next() {
		v, err := scanIpamVlan(rows)
		if err != nil {
			writeV2Error(w, http.StatusInternalServerError, "reading an IPAM VLAN failed")
			return
		}
		if _, err := uuid.Parse(v.ID); err != nil {
			continue
		}
		items = append(items, v)
	}
	if err := rows.Err(); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading IPAM VLANs failed")
		return
	}
	var next *string
	if len(items) == pageSize {
		c := strconv.Itoa(page + 1)
		next = &c
	}
	writeV2JSON(w, http.StatusOK, IpamVlanPage{Items: items, NextCursor: next})
}

// GetIPAMVlan handles GET /api/v2/ipam/vlans/{id}.
func GetIPAMVlan(w http.ResponseWriter, r *http.Request) {
	db, ok := vlanDBV2()
	if !ok {
		writeV2Error(w, http.StatusServiceUnavailable, "IPAM services are not initialized")
		return
	}
	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "VLAN id must be a UUID")
		return
	}
	v, err := scanIpamVlan(db.QueryRow(`SELECT id, site_id, space_id, number, name, revision
		FROM ipam_vlans WHERE id = ?`, id))
	if err == sql.ErrNoRows {
		writeV2Error(w, http.StatusNotFound, "no IPAM VLAN with that id")
		return
	}
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading the IPAM VLAN failed")
		return
	}
	writeV2JSON(w, http.StatusOK, v)
}

type vlanInput struct {
	SiteID  string `json:"siteId"`
	SpaceID string `json:"spaceId"`
	Number  *int   `json:"number"`
	Name    string `json:"name"`
}

func validateVlanInput(b vlanInput) *v2contract.FieldError {
	if _, err := uuid.Parse(b.SiteID); err != nil {
		return &v2contract.FieldError{Type: "about:blank", Status: http.StatusBadRequest,
			Code: "VALIDATION_FAILED", Field: "siteId", Detail: "siteId must be a UUID"}
	}
	if _, err := uuid.Parse(b.SpaceID); err != nil {
		return &v2contract.FieldError{Type: "about:blank", Status: http.StatusBadRequest,
			Code: "VALIDATION_FAILED", Field: "spaceId", Detail: "spaceId must be a UUID"}
	}
	// SPEC §151: 0 and 4095 are not business VLANs. The storage CHECK enforces
	// this too; refusing here gives a precise field error instead of a 500.
	if b.Number == nil || *b.Number < 1 || *b.Number > 4094 {
		return &v2contract.FieldError{Type: "about:blank", Status: http.StatusBadRequest,
			Code: "VALIDATION_FAILED", Field: "number", Detail: "number must be between 1 and 4094"}
	}
	if strings.TrimSpace(b.Name) == "" || len(b.Name) > 4096 {
		return &v2contract.FieldError{Type: "about:blank", Status: http.StatusBadRequest,
			Code: "VALIDATION_FAILED", Field: "name", Detail: "name must be 1-4096 characters"}
	}
	return nil
}

// CreateIPAMVlan handles POST /api/v2/ipam/vlans.
func CreateIPAMVlan(w http.ResponseWriter, r *http.Request) {
	key, err := v2contract.IdempotencyKey(r)
	if err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	db, ok := vlanDBV2()
	if !ok {
		writeV2Error(w, http.StatusServiceUnavailable, "IPAM services are not initialized")
		return
	}
	scope := "post-ipam-vlans"
	digest := requestDigest(r)
	if prior, err := findIdempotent(db, scope, key, digest); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	} else if prior != nil {
		replayStoredMutation(w, prior)
		return
	}
	var body vlanInput
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a JSON body is required")
		return
	}
	if ferr := validateVlanInput(body); ferr != nil {
		v2contract.WriteProblem(w, ferr.Problem())
		return
	}
	id := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO ipam_vlans (id, site_id, space_id, number, name, revision)
		VALUES (?, ?, ?, ?, ?, 1)`, id, body.SiteID, body.SpaceID, *body.Number,
		strings.TrimSpace(body.Name)); err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			writeV2Error(w, http.StatusConflict, "that VLAN number is already used in this space")
			return
		}
		writeV2Error(w, http.StatusInternalServerError, "creating the IPAM VLAN failed")
		return
	}
	v := IpamVlan{SiteID: body.SiteID, SpaceID: body.SpaceID, Number: *body.Number,
		Name: strings.TrimSpace(body.Name), ID: id, Revision: "1"}
	payload, _ := json.Marshal(v)
	if err := saveIdempotent(db, scope, key, digest, http.StatusCreated, payload); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	writeV2JSON(w, http.StatusCreated, v)
}

// PatchIPAMVlan handles PATCH /api/v2/ipam/vlans/{id}.
func PatchIPAMVlan(w http.ResponseWriter, r *http.Request) {
	db, ok := vlanDBV2()
	if !ok {
		writeV2Error(w, http.StatusServiceUnavailable, "IPAM services are not initialized")
		return
	}
	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "VLAN id must be a UUID")
		return
	}
	var body vlanInput
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a JSON body is required")
		return
	}
	cur, err := scanIpamVlan(db.QueryRow(`SELECT id, site_id, space_id, number, name, revision
		FROM ipam_vlans WHERE id = ?`, id))
	if err == sql.ErrNoRows {
		writeV2Error(w, http.StatusNotFound, "no IPAM VLAN with that id")
		return
	}
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading the VLAN failed")
		return
	}
	if body.SiteID != "" {
		cur.SiteID = body.SiteID
	}
	if body.SpaceID != "" {
		cur.SpaceID = body.SpaceID
	}
	if body.Number != nil {
		cur.Number = *body.Number
	}
	if strings.TrimSpace(body.Name) != "" {
		cur.Name = strings.TrimSpace(body.Name)
	}
	if ferr := validateVlanInput(vlanInput{SiteID: cur.SiteID, SpaceID: cur.SpaceID,
		Number: &cur.Number, Name: cur.Name}); ferr != nil {
		v2contract.WriteProblem(w, ferr.Problem())
		return
	}
	rev, _ := strconv.ParseInt(cur.Revision, 10, 64)
	if _, err := db.Exec(`UPDATE ipam_vlans SET site_id = ?, space_id = ?, number = ?,
		name = ?, revision = ?, updated_at = datetime('now') WHERE id = ?`,
		cur.SiteID, cur.SpaceID, cur.Number, cur.Name, rev+1, id); err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			writeV2Error(w, http.StatusConflict, "that VLAN number is already used in this space")
			return
		}
		writeV2Error(w, http.StatusInternalServerError, "updating the VLAN failed")
		return
	}
	cur.Revision = strconv.FormatInt(rev+1, 10)
	writeV2JSON(w, http.StatusOK, cur)
}

// DeleteIPAMVlan handles DELETE /api/v2/ipam/vlans/{id}.
func DeleteIPAMVlan(w http.ResponseWriter, r *http.Request) {
	db, ok := vlanDBV2()
	if !ok {
		writeV2Error(w, http.StatusServiceUnavailable, "IPAM services are not initialized")
		return
	}
	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "VLAN id must be a UUID")
		return
	}
	res, err := db.Exec(`DELETE FROM ipam_vlans WHERE id = ?`, id)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "deleting the VLAN failed")
		return
	}
	if affected, err := res.RowsAffected(); err == nil && affected == 0 {
		writeV2Error(w, http.StatusNotFound, "no IPAM VLAN with that id")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
