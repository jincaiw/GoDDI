package handler

import (
	"net/http"

	"github.com/jincaiw/GoDDI/internal/api/response"
	"github.com/jincaiw/GoDDI/internal/audit"
)

// ListAuditLogs handles GET /api/v1/logs/audit
func (h *Handlers) ListAuditLogs(w http.ResponseWriter, r *http.Request) {
	page, pageSize := response.ParsePagination(r)

	filter := audit.AuditFilter{
		UserID:       r.URL.Query().Get("user_id"),
		ResourceType: r.URL.Query().Get("resource_type"),
		Action:       r.URL.Query().Get("action"),
		Page:         page,
		PageSize:     pageSize,
	}

	// R11-006/R11-007: a time filter the server cannot interpret is refused.
	// Silently dropping it would answer with every row, which reads as "this
	// window contains everything" instead of "your window is invalid".
	if day := r.URL.Query().Get("local_day"); day != "" {
		start, end, err := audit.DayRange(day, r.URL.Query().Get("zone"))
		if err != nil {
			response.BadRequest(w, err.Error())
			return
		}
		filter.StartTime, filter.EndTime = &start, &end
	}
	if raw := r.URL.Query().Get("start_time"); raw != "" {
		t, err := audit.ParseInstant(raw)
		if err != nil {
			response.BadRequest(w, err.Error())
			return
		}
		filter.StartTime = &t
	}
	if raw := r.URL.Query().Get("end_time"); raw != "" {
		t, err := audit.ParseInstant(raw)
		if err != nil {
			response.BadRequest(w, err.Error())
			return
		}
		filter.EndTime = &t
	}
	if filter.StartTime != nil && filter.EndTime != nil &&
		!filter.StartTime.Before(*filter.EndTime) {
		response.BadRequest(w, "the range must start before it ends")
		return
	}

	logs, total, err := h.auditMgr.QueryLogs(filter)
	if err != nil {
		response.InternalError(w, "查询审计日志失败")
		return
	}

	response.OKPaginated(w, logs, total, page, pageSize)
}

// ListLoginHistory handles GET /api/v1/logs/login
func (h *Handlers) ListLoginHistory(w http.ResponseWriter, r *http.Request) {
	page, pageSize := response.ParsePagination(r)
	userID := r.URL.Query().Get("user_id")

	history, total, err := h.auditMgr.QueryLoginHistory(userID, page, pageSize)
	if err != nil {
		response.InternalError(w, "查询登录历史失败")
		return
	}

	response.OKPaginated(w, history, total, page, pageSize)
}
