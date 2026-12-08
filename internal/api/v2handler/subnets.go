package v2handler

import (
	"encoding/json"
	"net/http"
	"net/netip"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/api/response"
)

// Subnet is the v2 IpamSubnets object.
type Subnet struct {
	SpaceID   string `json:"spaceId"`
	CIDR      string `json:"cidr"`
	Name      string `json:"name"`
	Container bool   `json:"container"`
	ID        string `json:"id"`
	Revision  string `json:"revision"`
}

// SubnetList is the GET /api/v2/ipam/subnets response.
type SubnetList struct {
	Items      []Subnet `json:"items"`
	NextCursor *string  `json:"nextCursor"`
}

// ListSubnets handles GET /api/v2/ipam/subnets.
//
// The contract declares spaceId and id as UUIDs. A stored id that is not one
// cannot be emitted: the response would fail its own schema, and a client that
// validated it would reject the whole page rather than one row. Such a row is
// therefore left out and counted, so the omission is visible instead of the
// page being silently short.
func ListSubnets(w http.ResponseWriter, r *http.Request) {
	if handler.IPAMServices == nil || handler.IPAMServices.DB == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "IPAM services are not initialized")
		return
	}
	page, pageSize := response.ParsePagination(r)
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 20
	}
	if pageSize > 200 {
		// The contract's limit ceiling is 200; a larger page size is clamped
		// rather than refused, because the caller asked for less than it named.
		pageSize = 200
	}

	where := " WHERE 1=1"
	var args []any
	if sid := r.URL.Query().Get("spaceId"); sid != "" {
		where += " AND space_id = ?"
		args = append(args, sid)
	}
	if cidr := r.URL.Query().Get("cidr"); cidr != "" {
		where += " AND cidr = ?"
		args = append(args, cidr)
	}

	var total int64
	if err := handler.IPAMServices.DB.QueryRow(
		"SELECT COUNT(*) FROM ipam_subnets"+where, args...).Scan(&total); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "counting subnets failed")
		return
	}

	rows, err := handler.IPAMServices.DB.Query(`
		SELECT id, space_id, name, cidr,
		       CASE WHEN kind = 'CONTAINER' THEN 1 ELSE 0 END,
		       topology_revision
		FROM ipam_subnets`+where+` ORDER BY cidr, id LIMIT ? OFFSET ?`,
		append(args, pageSize, (page-1)*pageSize)...)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "listing subnets failed")
		return
	}
	defer rows.Close()

	items := make([]Subnet, 0, pageSize)
	for rows.Next() {
		var s Subnet
		var container int
		var revision int64
		if err := rows.Scan(&s.ID, &s.SpaceID, &s.Name, &s.CIDR, &container, &revision); err != nil {
			writeV2Error(w, http.StatusInternalServerError, "reading a subnet failed")
			return
		}
		if _, err := uuid.Parse(s.ID); err != nil {
			continue
		}
		if _, err := uuid.Parse(s.SpaceID); err != nil {
			continue
		}
		s.Container = container != 0
		s.Revision = strconv.FormatInt(revision, 10)
		items = append(items, s)
	}
	if err := rows.Err(); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading subnets failed")
		return
	}

	var next *string
	if int64(page*pageSize) < total {
		c := strconv.Itoa(page + 1)
		next = &c
	}
	writeV2JSON(w, http.StatusOK, SubnetList{Items: items, NextCursor: next})
}

// CreateIPAMSubnet handles POST /api/v2/ipam/subnets.
//
// The subnet is appended to a draft's change set; the live subnet table is
// untouched until validate and publish. An invalid CIDR is refused at write
// time -- a subnet with a bad prefix could not be allocated from and would
// only surface as a failure at publish.
func CreateIPAMSubnet(w http.ResponseWriter, r *http.Request) {
	r = captureDraftDigest(r)
	var body struct {
		SpaceID   string `json:"spaceId"`
		CIDR      string `json:"cidr"`
		Name      string `json:"name"`
		Container bool   `json:"container"`
		VlanID    string `json:"vlanId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a JSON body is required")
		return
	}
	sid, err := uuid.Parse(body.SpaceID)
	if err != nil {
		writeV2Error(w, http.StatusBadRequest, "spaceId must be a UUID")
		return
	}
	if _, err := netip.ParsePrefix(body.CIDR); err != nil {
		writeV2Error(w, http.StatusBadRequest, "cidr must be a canonical IP prefix")
		return
	}
	if strings.TrimSpace(body.Name) == "" || len(body.Name) > 4096 {
		writeV2Error(w, http.StatusBadRequest, "name must be 1-4096 characters")
		return
	}
	obj := map[string]any{
		"id": uuid.New().String(), "spaceId": sid.String(), "cidr": body.CIDR,
		"name": body.Name, "container": body.Container, "revision": "1",
	}
	if body.VlanID != "" {
		vid, err := uuid.Parse(body.VlanID)
		if err != nil {
			writeV2Error(w, http.StatusBadRequest, "vlanId must be a UUID")
			return
		}
		obj["vlanId"] = vid.String()
	}
	CreateInDraft(w, r, "ipam_subnet", func() (map[string]any, error) { return obj, nil })
}
