package handler

import (
	"encoding/json"
	"errors"
	"github.com/jincaiw/GoDDI/internal/dhcp/reservation"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/jincaiw/GoDDI/internal/api/response"
	"github.com/jincaiw/GoDDI/internal/dhcp/lease"
)

// ListDHCPLeases lists DHCP leases with pagination and filtering.
func ListDHCPLeases(w http.ResponseWriter, r *http.Request) {
	if DHCPServices == nil || DHCPServices.LeaseMgr == nil {
		response.InternalError(w, "DHCP服务未初始化")
		return
	}

	page, pageSize := response.ParsePagination(r)

	filter := lease.LeaseFilter{
		ScopeID:    r.URL.Query().Get("scope_id"),
		Status:     lease.LeaseStatus(r.URL.Query().Get("status")),
		MACAddress: r.URL.Query().Get("mac"),
		IPAddress:  r.URL.Query().Get("ip"),
		Hostname:   r.URL.Query().Get("hostname"),
		Search:     r.URL.Query().Get("search"),
		Page:       page,
		PageSize:   pageSize,
	}

	leases, total, err := DHCPServices.LeaseMgr.ListLeases(filter)
	if err != nil {
		response.InternalErrorWithLog(w, "列表查询失败", err)
		return
	}

	if leases == nil {
		leases = []lease.Lease{}
	}

	response.OKPaginated(w, leases, total, page, pageSize)
}

// GetDHCPLease retrieves a DHCP lease by ID.
func GetDHCPLease(w http.ResponseWriter, r *http.Request) {
	if DHCPServices == nil || DHCPServices.LeaseMgr == nil {
		response.InternalError(w, "DHCP服务未初始化")
		return
	}

	id := chi.URLParam(r, "id")
	if id == "" {
		response.BadRequest(w, "缺少租约ID")
		return
	}

	l, err := DHCPServices.LeaseMgr.GetLease(id)
	if err != nil {
		response.NotFound(w, err.Error())
		return
	}

	response.OK(w, l)
}

// DeleteDHCPLease releases a DHCP lease.
//
// A lease record lives on the data plane, which owns it and overwrites the
// console's copy on every replication pass. Releasing it here would report
// success and then be undone without a trace, so when the console is reading a
// replica the write is refused and the operator is told where the lease is.
func DeleteDHCPLease(w http.ResponseWriter, r *http.Request) {
	if DHCPServices == nil || DHCPServices.LeaseMgr == nil {
		response.InternalError(w, "DHCP服务未初始化")
		return
	}
	if DHCPServices.LeasesAreReplica {
		response.Conflict(w,
			"租约由 DHCP 数据面持有，控制台读到的是副本；请在数据面所在进程上释放，"+
				"否则下一次同步会覆盖此处所做的修改")
		return
	}
	id := chi.URLParam(r, "id")
	if id == "" {
		response.BadRequest(w, "缺少租约ID")
		return
	}
	if DHCPServices.MutationOwner == nil {
		response.ServiceUnavailable(w, "DHCP租约变更所有者未就绪", nil)
		return
	}

	if err := DHCPServices.MutationOwner.ReleaseLeaseFromManagement(id); err != nil {
		response.InternalErrorWithLog(w, "释放租约失败", err)
		return
	}

	response.OK(w, map[string]string{"id": id})
}

// LeaseReservation is read-only on GET. A POST must carry the reviewed
// digest and passes through the normal DHCP writer and configuration gates.
func LeaseReservation(w http.ResponseWriter, r *http.Request) {
	svc := DHCPServices
	if svc == nil || svc.ReservMgr == nil || svc.LeasesAreReplica || svc.ActiveLeaseDB == nil {
		response.ServiceUnavailable(w, "无法在此节点核实租约归属，请在租约所属节点操作", nil)
		return
	}
	var input struct {
		Digest string `json:"digest"`
	}
	if r.Method == http.MethodPost {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048)).Decode(&input); err != nil || len(input.Digest) != 64 {
			response.BadRequest(w, "请先核对当前租约并提交预览摘要")
			return
		}
	}
	plan, err := svc.ReservMgr.Promote(r.Context(), svc.ActiveLeaseDB, chi.URLParam(r, "id"), input.Digest)
	switch {
	case errors.Is(err, reservation.ErrBindingChanged):
		response.Conflict(w, "租约或作用域无效或已变化，请重新预览")
	case errors.Is(err, reservation.ErrDuplicate):
		response.Conflict(w, "已有保留或地址保护与当前租约冲突")
	case err != nil:
		response.InternalErrorWithLog(w, "无法核实租约或创建保留", err)
	default:
		w.Header().Set("Cache-Control", "private, no-store")
		response.OK(w, plan)
	}
}
