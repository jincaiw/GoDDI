package v2handler

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/handler"
)

// IPAMAddress is the v2 IpamAddresses object.
type IPAMAddress struct {
	SubnetID string `json:"subnetId"`
	Address  string `json:"address"`
	Plan     string `json:"plan"`
	Hostname string `json:"hostname,omitempty"`
	ID       string `json:"id"`
	Revision string `json:"revision"`
}

// IPAMAddressList is the GET /api/v2/ipam/addresses response.
type IPAMAddressList struct {
	Items      []IPAMAddress `json:"items"`
	NextCursor *string       `json:"nextCursor"`
}

// v2AddressPlan maps the product's allocation status onto the contract's plan
// enum. The two vocabularies are not one-to-one, so the mapping follows what
// the plan means rather than the literal word.
func v2AddressPlan(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "static":
		return "static"
	case "reserved":
		return "reserved"
	case "dhcp", "used":
		// Dynamically handed out: the address comes from the pool, not from a
		// fixed assignment.
		return "pool"
	case "gateway", "excluded":
		// Structural addresses that are never handed to a client.
		return "excluded"
	default:
		return "unassigned"
	}
}

// listIPAMAddresses is shared by list and detail.
func listIPAMAddresses(w http.ResponseWriter, r *http.Request, detailID string) {
	if handler.IPAMServices == nil || handler.IPAMServices.DB == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "IPAM services are not initialized")
		return
	}
	db := handler.IPAMServices.DB
	page, pageSize := responsePage(r)
	var where string
	var args []any
	if detailID != "" {
		where = " WHERE id = ?"
		args = append(args, detailID)
	} else {
		if sid := r.URL.Query().Get("subnetId"); sid != "" {
			where = " WHERE subnet_id = ?"
			args = append(args, sid)
		}
	}
	rows, err := db.Query(`
		SELECT id, subnet_id, ip_address, status, COALESCE(hostname, '')
		FROM ipam_addresses`+where+` ORDER BY ip_address, id LIMIT ? OFFSET ?`,
		append(args, pageSize, (page-1)*pageSize)...)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "listing IPAM addresses failed")
		return
	}
	defer rows.Close()
	items := make([]IPAMAddress, 0, pageSize)
	for rows.Next() {
		var a IPAMAddress
		var status string
		var hostname sql.NullString
		if err := rows.Scan(&a.ID, &a.SubnetID, &a.Address, &status, &hostname); err != nil {
			writeV2Error(w, http.StatusInternalServerError, "reading an IPAM address failed")
			return
		}
		if _, err := uuid.Parse(a.ID); err != nil {
			continue
		}
		if _, err := uuid.Parse(a.SubnetID); err != nil {
			continue
		}
		a.Plan = v2AddressPlan(status)
		a.Hostname = hostname.String
		a.Revision = "0"
		items = append(items, a)
	}
	if err := rows.Err(); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading IPAM addresses failed")
		return
	}
	if detailID != "" {
		if len(items) == 0 {
			writeV2Error(w, http.StatusNotFound, "IPAM address not found")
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
	writeV2JSON(w, http.StatusOK, IPAMAddressList{Items: items, NextCursor: next})
}

// ListIPAMAddresses handles GET /api/v2/ipam/addresses.
func ListIPAMAddresses(w http.ResponseWriter, r *http.Request) {
	r = captureDraftDigest(r)
	listIPAMAddresses(w, r, "")
}

// GetIPAMAddress handles GET /api/v2/ipam/addresses/{id}.
func GetIPAMAddress(w http.ResponseWriter, r *http.Request) {
	r = captureDraftDigest(r)
	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "address id must be a UUID")
		return
	}
	listIPAMAddresses(w, r, id)
}

// CreateIPAMAddress handles POST /api/v2/ipam/addresses.
//
// The plan vocabulary is the contract's, not the product's status vocabulary;
// a write keeps plan as the caller supplied it and the read path maps the
// stored status back to plan. An assetId that is not a UUID is refused rather
// than stored as a dangling reference.
func CreateIPAMAddress(w http.ResponseWriter, r *http.Request) {
	r = captureDraftDigest(r)
	var body struct {
		SubnetID string `json:"subnetId"`
		Address  string `json:"address"`
		Plan     string `json:"plan"`
		Hostname string `json:"hostname"`
		AssetID  string `json:"assetId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a JSON body is required")
		return
	}
	sid, err := uuid.Parse(body.SubnetID)
	if err != nil {
		writeV2Error(w, http.StatusBadRequest, "subnetId must be a UUID")
		return
	}
	if strings.TrimSpace(body.Address) == "" || len(body.Address) > 4096 {
		writeV2Error(w, http.StatusBadRequest, "address must be 1-4096 characters")
		return
	}
	switch v2AddressPlan(body.Plan) {
	case body.Plan:
		// plan is already a contract value; keep it verbatim.
	default:
		writeV2Error(w, http.StatusBadRequest, "plan is not a contract enum value")
		return
	}
	obj := map[string]any{
		"id": uuid.New().String(), "subnetId": sid.String(),
		"address": body.Address, "plan": body.Plan, "revision": "1",
	}
	if body.Hostname != "" {
		obj["hostname"] = body.Hostname
	}
	if body.AssetID != "" {
		aid, err := uuid.Parse(body.AssetID)
		if err != nil {
			writeV2Error(w, http.StatusBadRequest, "assetId must be a UUID")
			return
		}
		obj["assetId"] = aid.String()
	}
	CreateInDraft(w, r, "ipam_address", func() (map[string]any, error) { return obj, nil })
}
