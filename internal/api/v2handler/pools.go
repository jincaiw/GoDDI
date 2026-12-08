package v2handler

import (
	"encoding/json"
	"net/http"
	"net/netip"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/handler"
)

// DHCPPool is the v2 DhcpPools object.
type DHCPPool struct {
	ScopeID               string          `json:"scopeId"`
	Start                 string          `json:"start"`
	End                   string          `json:"end"`
	Enabled               bool            `json:"enabled"`
	ID                    string          `json:"id"`
	Revision              string          `json:"revision"`
	Exclusions            []PoolExclusion `json:"exclusions,omitempty"`
	Kind                  string          `json:"kind,omitempty"`
	DelegatedPrefixLength *int            `json:"delegatedPrefixLength,omitempty"`
}

type PoolExclusion struct {
	Start string `json:"start"`
	End   string `json:"end"`
}

// DHCPPoolList is the GET /api/v2/dhcp/pools response.
type DHCPPoolList struct {
	Items      []DHCPPool `json:"items"`
	NextCursor *string    `json:"nextCursor"`
}

// v2PoolKind maps a stored kind onto the contract enum. The table already
// constrains it to the two allowed values, but an unexpected value is mapped
// to "address" rather than emitted verbatim as a contract-illegal enum.
func v2PoolKind(k string) string {
	return LegacyPoolKind(k)
}

// LegacyPoolKind maps a stored pool kind onto the contract enum. It is
// exported so the historical default can be tested independently of the HTTP
// read path, whose current schema rejects an empty kind at insertion time.
func LegacyPoolKind(k string) string {
	if strings.TrimSpace(k) == "prefix_delegation" {
		return "prefix_delegation"
	}
	return "address"
}

// listDHCPPools is shared by the list and detail handlers so the two views
// cannot disagree about a pool's fields.
func listDHCPPools(w http.ResponseWriter, r *http.Request, detailID string) {
	if handler.DNSServices == nil || handler.DNSServices.DB == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "DHCP services are not initialized")
		return
	}
	db := handler.DNSServices.DB
	page, pageSize := responsePage(r)
	var where string
	var args []any
	if detailID != "" {
		where = " WHERE id = ?"
		args = append(args, detailID)
	} else {
		pageSize = 200
	}
	rows, err := db.Query(`
		SELECT id, scope_id, kind, start_ip, end_ip, COALESCE(delegated_prefix_length, 0),
		       COALESCE(enabled, 0), COALESCE(revision, 1)
		FROM dhcp_v6_pools`+where+` ORDER BY start_ip, id LIMIT ? OFFSET ?`,
		append(args, pageSize, (page-1)*pageSize)...)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "listing DHCP pools failed")
		return
	}
	// Drain and close before the per-row exclusions query: one connection.
	type poolRow struct {
		id, scopeID, kind, start, end string
		prefixLen, enabled, revision  int
	}
	var staged []poolRow
	for rows.Next() {
		var p poolRow
		if err := rows.Scan(&p.id, &p.scopeID, &p.kind, &p.start, &p.end,
			&p.prefixLen, &p.enabled, &p.revision); err != nil {
			rows.Close()
			writeV2Error(w, http.StatusInternalServerError, "reading a DHCP pool failed")
			return
		}
		staged = append(staged, p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		writeV2Error(w, http.StatusInternalServerError, "reading DHCP pools failed")
		return
	}
	rows.Close()

	items := make([]DHCPPool, 0, len(staged))
	for _, pr := range staged {
		if _, err := uuid.Parse(pr.id); err != nil {
			continue
		}
		if _, err := uuid.Parse(pr.scopeID); err != nil {
			continue
		}
		kind := v2PoolKind(pr.kind)
		pool := DHCPPool{
			ScopeID: pr.scopeID, Start: pr.start, End: pr.end,
			Enabled: pr.enabled != 0, ID: pr.id, Revision: strconv.Itoa(pr.revision),
			Kind: kind, Exclusions: []PoolExclusion{},
		}
		// The contract's conditional requires delegatedPrefixLength exactly
		// when kind is prefix_delegation, and forbids it otherwise.
		if kind == "prefix_delegation" {
			len := pr.prefixLen
			pool.DelegatedPrefixLength = &len
		}
		exRows, err := db.Query(`
			SELECT start_ip, end_ip FROM dhcp_v6_pool_exclusions
			WHERE pool_id = ? ORDER BY start_ip`, pr.id)
		if err != nil {
			writeV2Error(w, http.StatusInternalServerError, "reading pool exclusions failed")
			return
		}
		for exRows.Next() {
			var ex PoolExclusion
			if err := exRows.Scan(&ex.Start, &ex.End); err != nil {
				exRows.Close()
				writeV2Error(w, http.StatusInternalServerError, "reading an exclusion failed")
				return
			}
			pool.Exclusions = append(pool.Exclusions, ex)
		}
		exRows.Close()
		items = append(items, pool)
	}

	if detailID != "" {
		if len(items) == 0 {
			writeV2Error(w, http.StatusNotFound, "DHCP pool not found")
			return
		}
		writeV2JSON(w, http.StatusOK, items[0])
		return
	}
	var next *string
	if len(items) == 200 {
		c := strconv.Itoa(page + 1)
		next = &c
	}
	writeV2JSON(w, http.StatusOK, DHCPPoolList{Items: items, NextCursor: next})
}

// ListDHCPPools handles GET /api/v2/dhcp/pools.
func ListDHCPPools(w http.ResponseWriter, r *http.Request) {
	r = captureDraftDigest(r)
	listDHCPPools(w, r, "")
}

// GetDHCPPool handles GET /api/v2/dhcp/pools/{id}.
func GetDHCPPool(w http.ResponseWriter, r *http.Request) {
	r = captureDraftDigest(r)
	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "pool id must be a UUID")
		return
	}
	listDHCPPools(w, r, id)
}

// CreateDHCPPool handles POST /api/v2/dhcp/pools.
//
// The pool is appended to a draft's change set. Start and end must be real IP
// addresses, and a prefix_delegation pool must carry its delegated prefix
// length -- the contract's allOf requires it, and publishing without it would
// produce an unusable pool.
func CreateDHCPPool(w http.ResponseWriter, r *http.Request) {
	r = captureDraftDigest(r)
	var body struct {
		ScopeID    string `json:"scopeId"`
		Start      string `json:"start"`
		End        string `json:"end"`
		Enabled    bool   `json:"enabled"`
		Exclusions []struct {
			Start string `json:"start"`
			End   string `json:"end"`
		} `json:"exclusions"`
		Kind                  string `json:"kind"`
		DelegatedPrefixLength int    `json:"delegatedPrefixLength"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a JSON body is required")
		return
	}
	sid, err := uuid.Parse(body.ScopeID)
	if err != nil {
		writeV2Error(w, http.StatusBadRequest, "scopeId must be a UUID")
		return
	}
	startAddr, err := netip.ParseAddr(body.Start)
	if err != nil {
		writeV2Error(w, http.StatusBadRequest, "start must be an IP address")
		return
	}
	endAddr, err := netip.ParseAddr(body.End)
	if err != nil {
		writeV2Error(w, http.StatusBadRequest, "end must be an IP address")
		return
	}
	if startAddr.BitLen() != endAddr.BitLen() || startAddr.Compare(endAddr) > 0 {
		writeV2Error(w, http.StatusBadRequest, "start and end must be the same family with start <= end")
		return
	}
	if len(body.Exclusions) > 1000 {
		writeV2Error(w, http.StatusBadRequest, "too many exclusions")
		return
	}
	for _, ex := range body.Exclusions {
		if len(ex.Start) > 128 || len(ex.End) > 128 {
			writeV2Error(w, http.StatusBadRequest, "an exclusion endpoint is too long")
			return
		}
	}
	obj := map[string]any{
		"id": uuid.New().String(), "scopeId": sid.String(),
		"start": body.Start, "end": body.End, "enabled": body.Enabled, "revision": "1",
	}
	if len(body.Exclusions) > 0 {
		obj["exclusions"] = body.Exclusions
	}
	if body.Kind != "" {
		switch body.Kind {
		case "address":
			if body.DelegatedPrefixLength != 0 {
				writeV2Error(w, http.StatusBadRequest,
					"delegatedPrefixLength is only valid with kind=prefix_delegation")
				return
			}
			obj["kind"] = body.Kind
		case "prefix_delegation":
			if body.DelegatedPrefixLength < 1 || body.DelegatedPrefixLength > 128 {
				writeV2Error(w, http.StatusBadRequest,
					"prefix_delegation requires delegatedPrefixLength 1-128")
				return
			}
			obj["kind"] = body.Kind
			obj["delegatedPrefixLength"] = body.DelegatedPrefixLength
		default:
			writeV2Error(w, http.StatusBadRequest, "kind is not a contract enum value")
			return
		}
	}
	CreateInDraft(w, r, "dhcp_pool", func() (map[string]any, error) { return obj, nil })
}
