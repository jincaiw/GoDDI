package v2handler

import (
	"database/sql"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/dhcp/leasepolicy"
)

// DraftImpact is the v2 DraftImpact object. Every count is a canonical decimal
// string; the contract forbids filling unknown state with zero.
type DraftImpact struct {
	Digest           string   `json:"digest"`
	Blocked          bool     `json:"blocked"`
	ActiveLeaseCount string   `json:"activeLeaseCount"`
	HeldCount        string   `json:"heldCount"`
	QuarantinedCount string   `json:"quarantinedCount"`
	Reasons          []string `json:"reasons"`
	DraftVersion     string   `json:"draftVersion"`
	DraftID          string   `json:"draftId"`
}

// ImpactCounts are the three facts the data plane owns. The control-plane API
// must never guess them from the draft content.
type ImpactCounts struct {
	ActiveLeases int64
	Held         int64
	Quarantined  int64
}

var (
	impactMu       sync.RWMutex
	impactProvider func() (ImpactCounts, error)
)

// LeaseImpact samples only the lease owner. An indeterminate expiry makes
// this global context unknown, even if other rows have valid timestamps.
func LeaseImpact(db *sql.DB) (ImpactCounts, error) {
	var c ImpactCounts
	var unknown int
	err := db.QueryRow(`SELECT COUNT(*) FILTER(WHERE status='active' AND live),
	  (SELECT COUNT(*) FROM resource_hold),
	  COUNT(*) FILTER(WHERE status='conflict' AND live),COUNT(*)-COUNT(live)
	  FROM (SELECT status,`+leasepolicy.LiveSQL+` AS live FROM dhcp_leases
	    WHERE status IN ('active','conflict'))`).Scan(&c.ActiveLeases, &c.Held, &c.Quarantined, &unknown)
	if err != nil {
		return ImpactCounts{}, err
	}
	if unknown > 0 {
		return ImpactCounts{}, leasepolicy.ErrInvalidLeaseTime
	}
	return c, nil
}

// SetImpactProvider installs the data-plane count source. A process without a
// lease store leaves it nil, and the endpoint then refuses with 503 rather
// than reporting zero.
func SetImpactProvider(fn func() (ImpactCounts, error)) {
	impactMu.Lock()
	defer impactMu.Unlock()
	impactProvider = fn
}

func currentImpact() (ImpactCounts, error) {
	impactMu.RLock()
	fn := impactProvider
	impactMu.RUnlock()
	if fn == nil {
		return ImpactCounts{}, http.ErrNotSupported
	}
	return fn()
}

func liveLeaseDB() *sql.DB {
	if handler.DHCPServices == nil || handler.DHCPServices.LeasesAreReplica {
		return nil
	}
	return handler.DHCPServices.ActiveLeaseDB
}

// GetConfigDraftImpact handles GET /api/v2/config/drafts/{id}/impact.
func GetConfigDraftImpact(w http.ResponseWriter, r *http.Request) {
	ds := draftService()
	if ds == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "configuration services are not available")
		return
	}
	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "draft id must be a UUID")
		return
	}
	d, err := ds.Get(id)
	if err == sql.ErrNoRows {
		writeV2Error(w, http.StatusNotFound, "draft not found")
		return
	}
	if err != nil {
		writeV2Error(w, http.StatusNotFound, "draft not found")
		return
	}
	if !allowDraft(w, r, d, "read") {
		return
	}
	var counts ImpactCounts
	reasons := []string{}
	if d.ResourceType == "dhcp_scope" {
		report, err := ds.ScopeImpactFor(r.Context(), liveLeaseDB(), d)
		if err != nil {
			writeV2Error(w, http.StatusServiceUnavailable, "affected scope, live leases or address space are unknown; review the mapping and retry on the owner")
			return
		}
		w.Header().Set("X-GoDDI-Impact-Basis", "scope")
		counts = ImpactCounts{report.Active, report.Held, report.Quarantined}
		if report.Active > 0 {
			reasons = append(reasons, "active bindings intersect this scope")
		}
		if report.Held > 0 {
			reasons = append(reasons, "protected ranges overlap this scope in its address space")
		}
		if report.Quarantined > 0 {
			reasons = append(reasons, "quarantined addresses overlap this scope")
		}
		if report.Offers > 0 || report.Reservations > 0 {
			reasons = append(reasons, "offers or reservations intersect this scope")
		}
	} else {
		counts, err = currentImpact()
		if err != nil {
			writeV2Error(w, http.StatusServiceUnavailable, "global data-plane context is unavailable")
			return
		}
		w.Header().Set("X-GoDDI-Impact-Basis", "global")
		reasons = append(reasons, "global context only; direct pool impact cannot be inferred for this resource")
	}
	w.Header().Set("Cache-Control", "private, no-store")
	blocked := len(reasons) > 0
	out := DraftImpact{
		Digest: d.ContentHash, Blocked: blocked,
		ActiveLeaseCount: strconv.FormatInt(counts.ActiveLeases, 10),
		HeldCount:        strconv.FormatInt(counts.Held, 10),
		QuarantinedCount: strconv.FormatInt(counts.Quarantined, 10),
		Reasons:          reasons,
		DraftVersion:     strconv.FormatInt(d.Version, 10),
		DraftID:          d.ID,
	}
	w.Header().Set("X-Draft-ETag", d.ETag())
	writeV2JSON(w, http.StatusOK, out)
}

// RevisionImpact is the historical impact object. Unlike a draft impact it
// describes a stored revision and must never be used to authorise a new draft.
type RevisionImpact struct {
	RevisionID       string   `json:"revisionId"`
	Digest           string   `json:"digest"`
	Blocked          bool     `json:"blocked"`
	ActiveLeaseCount string   `json:"activeLeaseCount"`
	HeldCount        string   `json:"heldCount"`
	QuarantinedCount string   `json:"quarantinedCount"`
	Reasons          []string `json:"reasons"`
}

// GetConfigRevisionImpact handles GET /api/v2/config/revisions/{id}/impact.
func GetConfigRevisionImpact(w http.ResponseWriter, r *http.Request) {
	vs := revisionService()
	if vs == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "configuration services are not available")
		return
	}
	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "revision id must be a UUID")
		return
	}
	rev, err := vs.Get(id)
	if err != nil {
		writeV2Error(w, http.StatusNotFound, "revision not found")
		return
	}
	if !allowResource(w, r, string(rev.ResourceType), rev.ResourceID, "read") {
		return
	}
	w.Header().Set("X-GoDDI-Impact-Basis", "global")
	counts, err := currentImpact()
	if err != nil {
		writeV2Error(w, http.StatusServiceUnavailable,
			"the data-plane lease counts are not available on this node")
		return
	}
	reasons := []string{}
	if counts.ActiveLeases > 0 {
		reasons = append(reasons, "active leases exist globally at read time")
	}
	if counts.Held > 0 {
		reasons = append(reasons, "held ranges exist globally at read time")
	}
	if counts.Quarantined > 0 {
		reasons = append(reasons, "quarantined addresses exist globally at read time")
	}
	reasons = append(reasons, "historical impact is informational and does not authorise a new draft")
	out := RevisionImpact{
		RevisionID: rev.ID, Digest: rev.ContentHash,
		Blocked:          len(reasons) > 1,
		ActiveLeaseCount: strconv.FormatInt(counts.ActiveLeases, 10),
		HeldCount:        strconv.FormatInt(counts.Held, 10),
		QuarantinedCount: strconv.FormatInt(counts.Quarantined, 10),
		Reasons:          reasons,
	}
	writeV2JSON(w, http.StatusOK, out)
}
