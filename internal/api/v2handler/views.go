package v2handler

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/handler"
)

// DNSView is the v2 DnsViews object.
type DNSView struct {
	Name        string   `json:"name"`
	SourceCIDRs []string `json:"sourceCidrs"`
	Priority    int      `json:"priority"`
	ID          string   `json:"id"`
	Revision    string   `json:"revision"`
}

// DNSViewList is the GET /api/v2/dns/views response.
type DNSViewList struct {
	Items      []DNSView `json:"items"`
	NextCursor *string   `json:"nextCursor"`
}

// ListDNSViews handles GET /api/v2/dns/views.
func ListDNSViews(w http.ResponseWriter, r *http.Request) {
	if handler.DNSServices == nil || handler.DNSServices.DB == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "DNS services are not initialized")
		return
	}
	db := handler.DNSServices.DB
	page, pageSize := responsePage(r)
	rows, err := db.Query(`
		SELECT id, name, source_cidrs, priority, revision
		FROM dns_views ORDER BY priority DESC, name LIMIT ? OFFSET ?`,
		pageSize, (page-1)*pageSize)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "listing DNS views failed")
		return
	}
	defer rows.Close()
	items := make([]DNSView, 0, pageSize)
	for rows.Next() {
		var v DNSView
		var raw string
		var revision int64
		if err := rows.Scan(&v.ID, &v.Name, &raw, &v.Priority, &revision); err != nil {
			writeV2Error(w, http.StatusInternalServerError, "reading a DNS view failed")
			return
		}
		if _, err := uuid.Parse(v.ID); err != nil {
			continue
		}
		v.SourceCIDRs = []string{}
		if err := json.Unmarshal([]byte(raw), &v.SourceCIDRs); err != nil {
			// A malformed CIDR list cannot be represented faithfully; skip the
			// row rather than emit an empty list that hides a real restriction.
			continue
		}
		v.Revision = strconv.FormatInt(revision, 10)
		items = append(items, v)
	}
	if err := rows.Err(); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading DNS views failed")
		return
	}
	var next *string
	if len(items) == pageSize {
		c := strconv.Itoa(page + 1)
		next = &c
	}
	writeV2JSON(w, http.StatusOK, DNSViewList{Items: items, NextCursor: next})
}

// GetDNSView handles GET /api/v2/dns/views/{id}.
func GetDNSView(w http.ResponseWriter, r *http.Request) {
	if handler.DNSServices == nil || handler.DNSServices.DB == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "DNS services are not initialized")
		return
	}
	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "view id must be a UUID")
		return
	}
	var v DNSView
	var raw string
	var revision int64
	if err := handler.DNSServices.DB.QueryRow(`
		SELECT id, name, source_cidrs, priority, revision FROM dns_views WHERE id = ?`, id).
		Scan(&v.ID, &v.Name, &raw, &v.Priority, &revision); err != nil {
		writeV2Error(w, http.StatusNotFound, "DNS view not found")
		return
	}
	v.SourceCIDRs = []string{}
	if err := json.Unmarshal([]byte(raw), &v.SourceCIDRs); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "the view has an invalid CIDR list")
		return
	}
	v.Revision = strconv.FormatInt(revision, 10)
	writeV2JSON(w, http.StatusOK, v)
}
