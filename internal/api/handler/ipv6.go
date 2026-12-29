package handler

import (
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/jincaiw/GoDDI/internal/api/response"
	"github.com/jincaiw/GoDDI/internal/ddi"
	"github.com/jincaiw/GoDDI/internal/rbac"
)

func localV6() (*sql.DB, string) {
	s := DHCPServices
	if s == nil || s.LeasesAreReplica {
		return nil, "unavailable"
	}
	if s.IPv6Listening == nil {
		return nil, "disabled"
	}
	if s.ActiveLeaseDB == nil {
		return nil, "unavailable"
	}
	if !s.IPv6Listening.Load() {
		return s.ActiveLeaseDB, "stopped"
	}
	return s.ActiveLeaseDB, "lab"
}

func IPv6PrefixPlan(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	if IPAMServices == nil || IPAMServices.DB == nil {
		response.ServiceUnavailable(w, "IPAM unavailable", nil)
		return
	}
	q := r.URL.Query()
	bits := 0
	if raw := q.Get("bits"); raw != "" {
		var err error
		bits, err = strconv.Atoi(raw)
		if err != nil || bits < 1 || bits > 128 {
			response.BadRequest(w, "Invalid IPv6 child length")
			return
		}
	}
	a := rbac.CurrentAccess(r.Context())
	canSeePools := a != nil && a.Allows("dhcp", "read")
	db, source := localV6()
	if source != "lab" {
		db = nil
	}
	plan, err := ddi.PrefixPlan(r.Context(), IPAMServices.DB, db, q.Get("space_id"), q.Get("parent_id"), bits, canSeePools)
	switch {
	case errors.Is(err, ddi.ErrInput):
		response.BadRequest(w, "Choose a prefix in this space and a longer child length")
	case err != nil:
		response.InternalErrorWithLog(w, "IPv6 planning unavailable", err)
	default:
		response.OK(w, plan)
	}
}

func IPv6Bindings(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	q := r.URL.Query()
	f := ddi.BindingFilter{DUID: strings.TrimSpace(q.Get("duid")), IAID: strings.TrimSpace(q.Get("iaid")), Resource: strings.TrimSpace(q.Get("resource")), Page: 1}
	if s := q.Get("page"); s != "" {
		f.Page, _ = strconv.Atoi(s)
	}
	db, source := localV6()
	data, err := ddi.IPv6History(r.Context(), db, source, f)
	switch {
	case errors.Is(err, ddi.ErrInput):
		response.BadRequest(w, "Invalid IPv6 address, prefix, DUID, IAID or page")
	case err != nil:
		response.InternalErrorWithLog(w, "DHCPv6 history unavailable", err)
	default:
		response.OK(w, data)
	}
}
