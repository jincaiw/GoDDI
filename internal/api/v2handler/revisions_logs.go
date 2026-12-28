package v2handler

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/configver"
	dnsquerylog "github.com/jincaiw/GoDDI/internal/dns"
	"github.com/jincaiw/GoDDI/internal/dns/queryprivacy"
)

// v2Revision is the v2 Revision object.
//
// nodeReceipts is deliberately empty when no per-node receipt is recorded:
// inventing one would tell an operator a node confirmed a revision it never
// saw. An empty array is a truthful statement that no receipt is known.
type v2Revision struct {
	ID           string          `json:"id"`
	Revision     string          `json:"revision"`
	Hash         string          `json:"hash"`
	State        string          `json:"state"`
	NodeReceipts []v2NodeReceipt `json:"nodeReceipts"`
}

type v2NodeReceipt struct {
	NodeID          string  `json:"nodeId"`
	AppliedRevision *string `json:"appliedRevision"`
	Hash            *string `json:"hash"`
	Status          string  `json:"status"`
}

// v2RevisionState maps a control-plane status onto the contract's state enum.
//
// applied means it reached the data plane; staged and persisted are recorded
// but not confirmed, so both are partial -- reporting them as published would
// hide the fact that a release is still outstanding.
func v2RevisionState(s string) string {
	switch s {
	case "applied":
		return "published"
	case "failed":
		return "failed"
	default:
		return "partial"
	}
}

// ListRevisions handles GET /api/v2/config/revisions.
func ListRevisions(w http.ResponseWriter, r *http.Request) {
	svc := revisionService()
	if svc == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "configuration revisions are not available")
		return
	}
	page, pageSize := responsePage(r)
	f := configverListFilter{
		Visibility: handler.ConfigVisibility(r),
		Page:       page, PageSize: pageSize,
		ResourceType: configver.ResourceType(strings.TrimSpace(r.URL.Query().Get("resourceType"))),
		ResourceID:   strings.TrimSpace(r.URL.Query().Get("resourceId")),
	}
	revs, total, err := svc.List(f)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "listing revisions failed")
		return
	}
	items := make([]v2Revision, 0, len(revs))
	for _, rev := range revs {
		if _, err := uuid.Parse(rev.ID); err != nil {
			continue
		}
		if !allowResource(w, r, string(rev.ResourceType), rev.ResourceID, "read") {
			return
		}
		hash := strings.ToLower(strings.TrimSpace(rev.ContentHash))
		if len(hash) != 64 || strings.Trim(hash, "0123456789abcdef") != "" {
			// The contract declares a 64-hex hash. A stored value that is not
			// one cannot be emitted without breaking the schema.
			continue
		}
		items = append(items, v2Revision{
			ID: rev.ID, Revision: strconv.FormatInt(rev.Revision, 10),
			Hash: hash, State: v2RevisionState(string(rev.Status)),
			NodeReceipts: []v2NodeReceipt{},
		})
	}
	var next *string
	if int64(page*pageSize) < total {
		c := strconv.Itoa(page + 1)
		next = &c
	}
	writeV2JSON(w, http.StatusOK, struct {
		Items      []v2Revision `json:"items"`
		NextCursor *string      `json:"nextCursor"`
	}{Items: items, NextCursor: next})
}

// GetRevision handles GET /api/v2/config/revisions/{id}.
func GetRevision(w http.ResponseWriter, r *http.Request) {
	svc := revisionService()
	if svc == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "configuration revisions are not available")
		return
	}
	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "revision id must be a UUID")
		return
	}
	rev, err := svc.Get(id)
	if err != nil {
		writeV2Error(w, http.StatusNotFound, "revision not found")
		return
	}
	hash := strings.ToLower(strings.TrimSpace(rev.ContentHash))
	if len(hash) != 64 || strings.Trim(hash, "0123456789abcdef") != "" {
		writeV2Error(w, http.StatusInternalServerError, "the stored revision has no valid hash")
		return
	}
	writeV2JSON(w, http.StatusOK, v2Revision{
		ID: rev.ID, Revision: strconv.FormatInt(rev.Revision, 10),
		Hash: hash, State: v2RevisionState(string(rev.Status)),
		NodeReceipts: []v2NodeReceipt{},
	})
}

// QueryLog is the v2 QueryLog object.
type QueryLog struct {
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	Rrtype     string  `json:"rrtype"`
	Rcode      string  `json:"rcode"`
	Client     string  `json:"client,omitempty"`
	ReceivedAt string  `json:"receivedAt"`
	DurationMs float64 `json:"durationMs"`
}

// ListQueryLogs handles GET /api/v2/dns/query-logs.
func ListQueryLogs(w http.ResponseWriter, r *http.Request) {
	if handler.DNSServices == nil || handler.DNSServices.DB == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "DNS services are not initialized")
		return
	}
	page, pageSize := responsePage(r)
	filters := dnsquerylog.QueryLogFilters{
		Domain:       r.URL.Query().Get("name"),
		QueryType:    r.URL.Query().Get("rrtype"),
		ResponseCode: r.URL.Query().Get("rcode"),
	}
	entries, total, err := dnsquerylog.QueryLogsContext(
		context.Background(), handler.DNSServices.DB, filters, page, pageSize)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "listing query logs failed")
		return
	}
	items := make([]QueryLog, 0, len(entries))
	policy := queryprivacy.Default()
	for _, e := range entries {
		id := strings.TrimSpace(e.ID)
		if _, err := uuid.Parse(id); err != nil {
			continue
		}
		received := parseLogTime(e.CreatedAt)
		if received == "" {
			continue
		}
		client, _, _ := policy.Redact(e.ClientIP, e.ClientPort, e.QueryName)
		items = append(items, QueryLog{
			ID: id, Name: e.QueryName, Rrtype: e.QueryType, Rcode: e.ResponseCode,
			Client: client, ReceivedAt: received, DurationMs: e.ResponseTimeMs,
		})
	}
	var next *string
	if int64(page*pageSize) < total {
		c := strconv.Itoa(page + 1)
		next = &c
	}
	writeV2JSON(w, http.StatusOK, struct {
		Items      []QueryLog `json:"items"`
		NextCursor *string    `json:"nextCursor"`
	}{Items: items, NextCursor: next})
}

// parseLogTime converts the store's SQLite timestamp into the RFC 3339 form
// the contract's date-time requires. An unreadable timestamp is dropped rather
// than emitted as an invalid date-time.
func parseLogTime(raw string) string {
	raw = strings.TrimSpace(raw)
	for _, layout := range []string{
		time.RFC3339Nano, time.RFC3339,
		"2006-01-02 15:04:05", "2006-01-02T15:04:05",
	} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC().Format(time.RFC3339)
		}
	}
	return ""
}
