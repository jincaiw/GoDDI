package v2handler

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/configdraft"
	"github.com/jincaiw/GoDDI/internal/configver"
)

// Draft is the v2 Draft object. The contract declares nine required fields and
// forbids extras, so the internal configdraft record is mapped explicitly.
type Draft struct {
	ID                string  `json:"id"`
	BaseRevision      string  `json:"baseRevision"`
	DraftVersion      string  `json:"draftVersion"`
	Label             string  `json:"label"`
	ContentHash       string  `json:"contentHash"`
	State             string  `json:"state"`
	ValidationID      *string `json:"validationId"`
	PublishedRevision *string `json:"publishedRevision"`
	UpdatedAt         string  `json:"updatedAt"`
}

// DraftList is the GET /api/v2/config/drafts response.
type DraftList struct {
	Items      []Draft `json:"items"`
	NextCursor *string `json:"nextCursor"`
}

// draftState derives the contract's state from what the draft actually holds.
//
// A draft with a current validation is "validated"; one without is "editing".
// publishing/published/failed/discarded are not inferable from the row alone,
// so they are never claimed: reporting "published" for a draft that was only
// ever saved would tell an operator a lie about what reached the data plane.
func draftState(validationID *string) string {
	if validationID != nil {
		return "validated"
	}
	return "editing"
}

// currentValidation returns the id of the validation that describes the draft's
// current version and content, or nil. An older validation does not make the
// draft validated: it describes a cut that no longer exists.
func currentValidation(s *configdraft.Service, d *configdraft.Draft) *string {
	rows, err := s.ValidationsFor(d.ID)
	if err != nil {
		return nil
	}
	for i := range rows {
		v := &rows[i]
		if v.DraftVersion == d.Version && v.ContentHash == d.ContentHash && v.Valid {
			id := v.ID
			return &id
		}
	}
	return nil
}

func v2Draft(s *configdraft.Service, d *configdraft.Draft) Draft {
	published := s.PublishedRevision(d.ID)
	label := d.Actor
	if label == "" {
		label = "draft-" + d.ID[:8]
	}
	updated := d.UpdatedAt
	if updated == "" {
		updated = time.Now().UTC().Format(time.RFC3339)
	}
	return Draft{
		ID: d.ID, BaseRevision: strconv.FormatInt(d.BaseRevision, 10),
		DraftVersion: strconv.FormatInt(d.Version, 10),
		Label:        label, ContentHash: d.ContentHash,
		State:             draftStateFor(s, d, published),
		ValidationID:      currentValidation(s, d),
		PublishedRevision: publishedRevisionString(published),
		UpdatedAt:         updated,
	}
}

func publishedRevisionString(rev int64) *string {
	if rev < 1 {
		return nil
	}
	v := strconv.FormatInt(rev, 10)
	return &v
}

// draftStateFor reports "published" only when a real revision was recorded. A
// saved draft that merely validated is still "validated", never "published".
func draftStateFor(s *configdraft.Service, d *configdraft.Draft, published int64) string {
	if published > 0 {
		return "published"
	}
	return draftState(currentValidation(s, d))
}

// draftService returns the configured draft service. It is installed by the
// router, which owns the control-plane database.
func draftService() *configdraft.Service { return v2DraftService }

// v2DraftService is set once at router construction. A nil service means the
// draft subsystem is not available and every draft route fails closed.
var v2DraftService *configdraft.Service

// SetDraftService installs the draft service for the v2 routes.
func SetDraftService(s *configdraft.Service) { v2DraftService = s }

// ListDrafts handles GET /api/v2/config/drafts.
func ListDrafts(w http.ResponseWriter, r *http.Request) {
	s := draftService()
	if s == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "configuration drafts are not available")
		return
	}
	// The contract scopes the list to a resource. Without a resource filter a
	// draft from any resource would be visible, which is a cross-resource read.
	rt := strings.TrimSpace(r.URL.Query().Get("resourceType"))
	rid := strings.TrimSpace(r.URL.Query().Get("resourceId"))
	if rt == "" || rid == "" {
		writeV2Error(w, http.StatusBadRequest, "resourceType and resourceId are required")
		return
	}
	if !allowResource(w, r, rt, rid, "read") {
		return
	}
	all, err := s.List(rt, rid)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "listing drafts failed")
		return
	}
	items := make([]Draft, 0, len(all))
	for i := range all {
		if changeZonesAllowed(r, all[i].ResourceType, all[i].Content, "read") {
			items = append(items, v2Draft(s, &all[i]))
		}
	}
	writeV2JSON(w, http.StatusOK, DraftList{Items: items, NextCursor: nil})
}

// GetDraft handles GET /api/v2/config/drafts/{id}.
func GetDraft(w http.ResponseWriter, r *http.Request) {
	s := draftService()
	if s == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "configuration drafts are not available")
		return
	}
	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "draft id must be a UUID")
		return
	}
	d, err := s.Get(id)
	if err != nil {
		writeV2Error(w, http.StatusNotFound, "draft not found")
		return
	}
	if !allowDraft(w, r, d, "read") {
		return
	}
	// A client that reads a draft must be able to carry the exact version it
	// saw into X-Draft-If-Match. Without the header it would have to guess from
	// the body, which defeats the draft CAS.
	w.Header().Set("X-Draft-ETag", d.ETag())
	writeV2JSON(w, http.StatusOK, v2Draft(s, d))
}

// configverService is installed by the router from the control-plane database.
var configverService *configver.Service

// SetConfigverService installs the revision service for the v2 routes.
func SetConfigverService(s *configver.Service) { configverService = s }

func revisionService() *configver.Service { return configverService }

// configverListFilter is the subset of configver.ListFilter the v2 route fills.
type configverListFilter = configver.ListFilter

// responsePage reads the contract's limit parameter, falling back to v1's
// page/page_size for a client that has not migrated. The ceiling is the
// contract's 200.
// responsePage implements the v2 pagination contract: page defaults to 1,
// limit defaults to 50 and is capped at 200 (SPEC §209). page_size is accepted
// as a compatibility alias for the earlier implementation but limit wins when
// both are present.
func responsePage(r *http.Request) (page, pageSize int) {
	page, _ = strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			pageSize = n
		}
	}
	if pageSize < 1 {
		pageSize, _ = strconv.Atoi(r.URL.Query().Get("page_size"))
	}
	if pageSize < 1 {
		pageSize = 50
	}
	if pageSize > 200 {
		pageSize = 200
	}
	return page, pageSize
}

func configverRollbackReq(target *configver.Revision, expected int64, reason string) configver.RollbackRequest {
	return configver.RollbackRequest{
		ResourceType: target.ResourceType, ResourceID: target.ResourceID,
		ToRevision: target.Revision, ExpectedRevision: expected,
		Actor: "v2-client", Note: reason,
	}
}
