package handler

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/jincaiw/GoDDI/internal/api/response"
	"github.com/jincaiw/GoDDI/internal/ddi"
	"github.com/jincaiw/GoDDI/internal/rbac"
)

func ReconcileInventory(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	if IPAMServices == nil || IPAMServices.DB == nil {
		response.ServiceUnavailable(w, "IPAM storage unavailable", nil)
		return
	}
	var out any
	var err error
	if r.Method == http.MethodPost {
		var in ddi.ReviewInput
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		d.DisallowUnknownFields()
		if d.Decode(&in) != nil || d.Decode(new(any)) != io.EOF {
			response.BadRequest(w, "Invalid review")
			return
		}
		out, err = ddi.ReviewInventory(r.Context(), IPAMServices.DB, rbac.GetUserID(r.Context()), in)
	} else {
		q := r.URL.Query()
		out, err = ddi.Inventory(r.Context(), IPAMServices.DB, q.Get("space_id"), q.Get("after"), q.Get("ip_address"))
	}
	switch {
	case err == nil:
		response.OK(w, out)
	case errors.Is(err, ddi.ErrStale):
		response.Conflict(w, "Evidence changed. Review the latest observations.")
	case errors.Is(err, ddi.ErrInput):
		response.BadRequest(w, "Check space, address, owner and deadline")
	default:
		response.InternalErrorWithLog(w, "Inventory unavailable", err)
	}
}
