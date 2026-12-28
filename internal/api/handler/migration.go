package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/jincaiw/GoDDI/internal/api/response"
	"github.com/jincaiw/GoDDI/internal/ddi"
	"github.com/jincaiw/GoDDI/internal/rbac"
)

// The route fixes kind and the permissions. User fields never select the
// operating domain, an arbitrary table, a role, or a lease database.
func MigrateCSV(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		if SystemServices == nil || SystemServices.DB == nil {
			response.ServiceUnavailable(w, "Control storage unavailable", nil)
			return
		}
		m := ddi.Migrator{DB: SystemServices.DB, User: rbac.GetUserID(r.Context()), Roles: rbac.GetRoleIDs(r.Context())}
		if kind == "records" {
			if DNSServices == nil || DNSServices.DB != m.DB {
				response.ServiceUnavailable(w, "DNS storage unavailable", nil)
				return
			}
			m.DNS = getRecordManager()
		}
		if kind == "reservations" && DHCPServices != nil && !DHCPServices.LeasesAreReplica && DHCPServices.DB == m.DB {
			m.Live = DHCPServices.ActiveLeaseDB
		}
		var in ddi.ImportInput
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
		d.DisallowUnknownFields()
		if d.Decode(&in) != nil || d.Decode(new(any)) != io.EOF {
			response.BadRequest(w, "Invalid mapping or CSV")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		result, err := m.Run(ctx, kind, in)
		switch {
		case errors.Is(err, ddi.ErrStale):
			response.Conflict(w, "Preview changed or contains conflicts. Review again.")
		case errors.Is(err, ddi.ErrOwner):
			response.ServiceUnavailable(w, "An active lease owner is required for reservation imports", nil)
		case errors.Is(err, ddi.ErrInput):
			response.BadRequest(w, "Check the UTF-8 CSV, unique headers, mapping and 500-row limit")
		case err != nil:
			response.InternalErrorWithLog(w, "Batch unavailable", err)
		default:
			if kind == "records" && result.Applied && !result.Replayed && result.Receipt != nil {
				seen := map[string]bool{}
				for _, s := range result.Receipt.Steps {
					if !seen[s.Parent] {
						recordRecordSetState(r, m.DB, s.Parent, "CSV batch "+result.Receipt.ID)
						seen[s.Parent] = true
					}
				}
			}
			response.OK(w, result)
		}
	}
}
