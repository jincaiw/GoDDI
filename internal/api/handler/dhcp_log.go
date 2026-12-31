package handler

import (
	"net/http"
	"strconv"

	"github.com/jincaiw/GoDDI/internal/api/response"
	dhcpinternal "github.com/jincaiw/GoDDI/internal/dhcp"
)

// ListDHCPLogs queries DHCP logs with pagination and filtering.
func ListDHCPLogs(w http.ResponseWriter, r *http.Request) {
	if DHCPServices == nil || DHCPServices.DB == nil {
		response.InternalError(w, "DHCP services not initialized")
		return
	}

	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-GoDDI-Log-Collection", strconv.FormatBool(DHCPServices.EventLogger != nil))
	page, pageSize := response.ParsePagination(r)

	filter := dhcpinternal.DHCPLogFilter{
		ScopeID:    r.URL.Query().Get("scope_id"),
		EventType:  dhcpinternal.DHCPEventType(r.URL.Query().Get("event_type")),
		MACAddress: r.URL.Query().Get("mac"),
		IPAddress:  r.URL.Query().Get("ip"),
		StartTime:  r.URL.Query().Get("start_time"),
		EndTime:    r.URL.Query().Get("end_time"),
		Page:       page,
		PageSize:   pageSize,
	}

	// The logger writes to the data plane, so the query must read from there
	// too. Falling back to DB keeps a single-process wiring that never set
	// LogDB working.
	logDB := DHCPServices.LogDB
	if logDB == nil {
		logDB = DHCPServices.DB
	}
	entries, total, err := dhcpinternal.QueryDHCPLogs(logDB, filter)
	if err != nil {
		response.InternalErrorWithLog(w, "failed to query DHCP logs", err)
		return
	}

	if entries == nil {
		entries = []dhcpinternal.DHCPLogEntry{}
	}

	response.OKPaginated(w, entries, total, page, pageSize)
}
