package handler

import (
	"github.com/jincaiw/GoDDI/internal/api/response"
	"github.com/jincaiw/GoDDI/internal/configdraft"
	"net/http"
	"strings"
)

// DraftScopeImpacts excludes already published snapshots. Unknown data is
// reported per draft without inventing a zero count or granting permission.
func DraftScopeImpacts(w http.ResponseWriter, r *http.Request) {
	scope := strings.TrimSpace(r.URL.Query().Get("scope_id"))
	if scope == "" {
		response.BadRequest(w, "scope_id required")
		return
	}
	svc := DHCPServices
	if svc == nil || svc.DB == nil {
		response.ServiceUnavailable(w, "control store unavailable", nil)
		return
	}
	ds := configdraft.New(svc.DB)
	drafts, err := ds.List("dhcp_scope", scope)
	if err != nil {
		response.InternalErrorWithLog(w, "cannot list scope drafts", err)
		return
	}
	type cut struct {
		ID      string                   `json:"id"`
		Version int64                    `json:"version"`
		Digest  string                   `json:"digest"`
		Report  *configdraft.ScopeImpact `json:"report"`
	}
	out := make([]cut, 0)
	for i := range drafts {
		d := &drafts[i]
		if ds.PublishedRevision(d.ID) != 0 {
			continue
		}
		var impact *configdraft.ScopeImpact
		if !svc.LeasesAreReplica && svc.ActiveLeaseDB != nil {
			impact, err = ds.ScopeImpactFor(r.Context(), svc.ActiveLeaseDB, d)
			if err != nil {
				impact = nil
			}
		}
		out = append(out, cut{d.ID, d.Version, d.ContentHash, impact})
	}
	w.Header().Set("Cache-Control", "private, no-store")
	response.OK(w, out)
}
