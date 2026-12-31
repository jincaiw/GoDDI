package handler

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/jincaiw/GoDDI/internal/api/response"
	"github.com/jincaiw/GoDDI/internal/ddi"
)

type branchOption struct {
	Kind  string `json:"kind"`
	ID    string `json:"id"`
	Name  string `json:"name"`
	Site  string `json:"site_id,omitempty"`
	Space string `json:"space_id,omitempty"`
	VLAN  int    `json:"vlan,omitempty"`
}

// BranchOptions reads existing v2 inventory, including v1 spaces without a site.
func BranchOptions(w http.ResponseWriter, r *http.Request) {
	inventoryOptions(w, r, true)
}

func InventoryOptions(w http.ResponseWriter, r *http.Request) {
	inventoryOptions(w, r, false)
}

func inventoryOptions(w http.ResponseWriter, r *http.Request, views bool) {
	if IPAMServices == nil || IPAMServices.DB == nil {
		response.ServiceUnavailable(w, "IPAM unavailable", nil)
		return
	}
	query := `
 SELECT 'site',id,name,'','','0' FROM ipam_sites
 UNION ALL SELECT 'space',id,name,COALESCE(site_id,''),id,0 FROM ipam_spaces WHERE lifecycle_state='active'
 UNION ALL SELECT 'vlan',id,name,site_id,space_id,number FROM ipam_vlans
 UNION ALL SELECT 'link',space_id,'',site_id,space_id,0 FROM ipam_space_sites`
	if views {
		query += " UNION ALL SELECT 'view',id,name,'','',0 FROM dns_views"
	}
	rows, err := IPAMServices.DB.QueryContext(r.Context(), query+" ORDER BY name")
	if err != nil {
		response.InternalErrorWithLog(w, "cannot read site inventory", err)
		return
	}
	defer rows.Close()
	out := make([]branchOption, 0)
	for rows.Next() {
		var o branchOption
		if err := rows.Scan(&o.Kind, &o.ID, &o.Name, &o.Site, &o.Space, &o.VLAN); err != nil {
			response.InternalErrorWithLog(w, "cannot read site inventory", err)
			return
		}
		out = append(out, o)
	}
	if err := rows.Err(); err != nil {
		response.InternalErrorWithLog(w, "cannot read site inventory", err)
		return
	}
	response.OK(w, out)
}

func PreviewBranch(w http.ResponseWriter, r *http.Request) {
	if IPAMServices == nil || IPAMServices.DB == nil {
		response.ServiceUnavailable(w, "IPAM unavailable", nil)
		return
	}
	var body struct {
		ddi.BranchInput
		Reviewed string `json:"reviewed"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		response.BadRequest(w, "invalid branch plan")
		return
	}
	p, err := ddi.PreviewBranch(r.Context(), IPAMServices.DB, body.BranchInput, body.Reviewed)
	switch {
	case errors.Is(err, ddi.ErrInvalidPlan):
		response.BadRequest(w, "invalid site, space, VLAN, view or subnet options")
	case errors.Is(err, ddi.ErrStale):
		response.Conflict(w, "plan changed")
	case err != nil:
		response.InternalErrorWithLog(w, "cannot preview branch", err)
	default:
		w.Header().Set("Cache-Control", "private, no-store")
		response.OK(w, p)
	}
}
