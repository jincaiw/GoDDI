package v2handler

import (
	"database/sql"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/google/uuid"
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
	counts, err := currentImpact()
	if err != nil {
		writeV2Error(w, http.StatusServiceUnavailable,
			"the data-plane lease counts are not available on this node")
		return
	}
	reasons := []string{}
	if counts.ActiveLeases > 0 {
		reasons = append(reasons, "active leases exist in the affected address space")
	}
	if counts.Held > 0 {
		reasons = append(reasons, "held address ranges exist in the affected space")
	}
	if counts.Quarantined > 0 {
		reasons = append(reasons, "quarantined addresses exist in the affected space")
	}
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
	counts, err := currentImpact()
	if err != nil {
		writeV2Error(w, http.StatusServiceUnavailable,
			"the data-plane lease counts are not available on this node")
		return
	}
	reasons := []string{}
	if counts.ActiveLeases > 0 {
		reasons = append(reasons, "active leases exist for this historical cut")
	}
	if counts.Held > 0 {
		reasons = append(reasons, "held ranges exist for this historical cut")
	}
	if counts.Quarantined > 0 {
		reasons = append(reasons, "quarantined addresses exist for this historical cut")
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
