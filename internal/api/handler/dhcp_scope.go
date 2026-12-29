package handler

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jincaiw/GoDDI/internal/api/response"
	"github.com/jincaiw/GoDDI/internal/configver"
	dhcpinternal "github.com/jincaiw/GoDDI/internal/dhcp"
	"github.com/jincaiw/GoDDI/internal/dhcp/capacity"
	"github.com/jincaiw/GoDDI/internal/dhcp/lease"
	"github.com/jincaiw/GoDDI/internal/dhcp/option"
	"github.com/jincaiw/GoDDI/internal/dhcp/reservation"
	"github.com/jincaiw/GoDDI/internal/dhcp/scope"
	dhcpserver "github.com/jincaiw/GoDDI/internal/dhcp/server"
	"github.com/jincaiw/GoDDI/internal/ipam"
)

// DHCPServices holds references to DHCP server components for API handlers.
var DHCPServices *DHCPServiceContainer

// dhcpInitOnce ensures DHCPServices is initialized exactly once.
var dhcpInitOnce sync.Once

// DHCPServiceContainer holds references to all DHCP service components.
type DHCPServiceContainer struct {
	PoolMonitor *capacity.Monitor
	DB          *sql.DB
	// LogDB is the database the DHCP event logger writes to. It is the data
	// plane's lease store, not the control plane: the request path logs there,
	// so a query against the control database reads a table that was never
	// written and fails with "no such column" rather than returning nothing.
	LogDB *sql.DB
	// ActiveLeaseDB is present only for the local SQLite mutation owner.
	// WAL projections and control-plane replicas cannot establish ownership.
	ActiveLeaseDB *sql.DB
	// IPv4Listening is set only after successful socket startup on the owner.
	IPv4Listening *atomic.Bool
	// nil when this process does not own an enabled DHCPv6 lab socket.
	IPv6Listening *atomic.Bool
	ScopeMgr      *scope.Manager
	LeaseMgr      dhcpserver.LeaseReader
	MutationOwner dhcpserver.LeaseMutationOwner
	ReservMgr     *reservation.Manager
	OptionMgr     *option.Manager
	EventLogger   *dhcpinternal.EventLogger

	// LeasesAreReplica marks the lease view as a copy.
	//
	// When the data plane runs in its own process, the rows the console reads
	// were pushed up by the process that owns them. Reading them is useful;
	// writing them is not, because the next push replaces them and the operator
	// sees an action that reported success and then quietly undid itself. With
	// this set, lease mutations are refused with an explanation instead.
	LeasesAreReplica bool
}

// InitDHCPServices initializes the DHCP service container for API handlers.
func InitDHCPServices(svc *DHCPServiceContainer) {
	dhcpInitOnce.Do(func() {
		DHCPServices = svc
	})
}

// --- Scope Handlers ---

func PoolIncidents(w http.ResponseWriter, r *http.Request) {
	if DHCPServices == nil || DHCPServices.PoolMonitor == nil {
		response.OK(w, map[string]any{"stale": true, "incidents": []capacity.Incident{}})
		return
	}
	out, err := DHCPServices.PoolMonitor.Read(r.Context())
	if err != nil {
		response.InternalErrorWithLog(w, "cannot read pool incidents", err)
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	response.OK(w, out)
}

// ListDHCPScopes lists DHCP scopes with pagination.
func ListDHCPScopes(w http.ResponseWriter, r *http.Request) {
	if DHCPServices == nil || DHCPServices.ScopeMgr == nil {
		response.InternalError(w, "DHCP服务未初始化")
		return
	}

	page, pageSize := response.ParsePagination(r)

	filter := scope.ScopeFilter{
		Name:     r.URL.Query().Get("name"),
		Subnet:   r.URL.Query().Get("subnet"),
		Page:     page,
		PageSize: pageSize,
	}
	if enabledStr := r.URL.Query().Get("enabled"); enabledStr != "" {
		enabled := enabledStr == "true"
		filter.Enabled = &enabled
	}

	scopes, total, err := DHCPServices.ScopeMgr.ListScopes(filter)
	if err != nil {
		response.InternalErrorWithLog(w, "列表查询失败", err)
		return
	}

	if scopes == nil {
		scopes = []scope.Scope{}
	}

	// The console shows how full a pool is. Computing it here keeps the answer
	// derived from the same lease rows the list was read from, instead of a
	// field the caller has to remember to fill in.
	response.OKPaginated(w, withScopeUsage(DHCPServices.LeaseMgr, scopes), total, page, pageSize)
}

// scopePlanRef is an optimistic-concurrency reference to a previewed scope
// plan. A create that carries one is only applied if the state the plan was
// built from is still the state on disk.
type scopePlanRef struct {
	SubnetID    string `json:"subnet_id"`
	Fingerprint string `json:"fingerprint"`
}

var (
	errPlanRefIncomplete    = errors.New("计划引用必须同时包含 subnet_id 与 fingerprint")
	errPlanCheckUnavailable = errors.New("无法校验作用域计划：IPAM 侧不可用")
)

// checkScopePlan refuses a create whose approved preview no longer describes
// the current state.
//
// A reference that cannot be checked is refused rather than ignored. A
// half-filled one means the caller changed their mind about what to send; one
// presented while the IPAM side is unreachable means the caller believes their
// preview was verified and it was not. Both are worse than a refusal, because
// the operator walks away thinking a check happened.
func checkScopePlan(ref *scopePlanRef) error {
	if ref.SubnetID == "" || ref.Fingerprint == "" {
		return errPlanRefIncomplete
	}
	if IPAMServices == nil || IPAMServices.Linkage == nil {
		return errPlanCheckUnavailable
	}
	return IPAMServices.Linkage.CheckDHCPScopePlan(ref.SubnetID, ref.Fingerprint)
}

// CreateDHCPScope creates a new DHCP scope.
func CreateDHCPScope(w http.ResponseWriter, r *http.Request) {
	if DHCPServices == nil || DHCPServices.ScopeMgr == nil {
		response.InternalError(w, "DHCP服务未初始化")
		return
	}

	// The plan reference is decoded alongside the scope rather than as part of
	// it: it describes the conversation, not the scope, and it must not end up
	// stored.
	var req struct {
		scope.ScopeOptions
		Plan *scopePlanRef `json:"plan,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.BadRequest(w, "无效的请求数据")
		return
	}
	opts := req.ScopeOptions

	if opts.Name == "" {
		response.BadRequest(w, "缺少名称")
		return
	}
	if opts.Subnet == "" {
		response.BadRequest(w, "缺少子网")
		return
	}
	if opts.StartIP == "" {
		response.BadRequest(w, "缺少起始IP")
		return
	}
	if opts.EndIP == "" {
		response.BadRequest(w, "缺少结束IP")
		return
	}

	// Validate IP address formats.
	startIP := net.ParseIP(opts.StartIP)
	if startIP == nil {
		response.BadRequest(w, "起始IP地址格式无效")
		return
	}
	endIP := net.ParseIP(opts.EndIP)
	if endIP == nil {
		response.BadRequest(w, "结束IP地址格式无效")
		return
	}

	// Validate that StartIP < EndIP.
	if bytes.Compare(startIP, endIP) >= 0 {
		response.BadRequest(w, "起始IP必须小于结束IP")
		return
	}

	// Validate subnet CIDR and range membership here so that user input
	// errors are reported as 400 instead of bubbling up as a 500 from the
	// storage layer.
	if opts.Subnet != "" {
		_, ipNet, err := net.ParseCIDR(opts.Subnet)
		if err != nil {
			response.BadRequest(w, "子网格式无效，应为CIDR格式如 192.168.1.0/24")
			return
		}
		if !ipNet.Contains(startIP) || !ipNet.Contains(endIP) {
			response.BadRequest(w, "起始/结束IP必须位于子网范围内")
			return
		}
	}

	if req.Plan != nil {
		switch err := checkScopePlan(req.Plan); {
		case err == nil:
		case errors.Is(err, errPlanRefIncomplete):
			response.BadRequest(w, err.Error())
			return
		case errors.Is(err, errPlanCheckUnavailable):
			response.ServiceUnavailable(w, err.Error(), nil)
			return
		case errors.Is(err, ipam.ErrDHCPScopePlanStale):
			response.Conflict(w, err.Error())
			return
		case errors.Is(err, ipam.ErrDHCPScopePlanConflict):
			var conflictErr *ipam.PlanConflictError
			if errors.As(err, &conflictErr) {
				response.ConflictWithData(w, err.Error(), map[string]interface{}{
					"subnet_id": conflictErr.SubnetID,
					"conflicts": conflictErr.Conflicts,
				})
			} else {
				response.Conflict(w, err.Error())
			}
			return
		default:
			response.InternalErrorWithLog(w, "校验作用域计划失败", err)
			return
		}
	}

	sc, err := DHCPServices.ScopeMgr.CreateScope(opts)
	if errors.Is(err, scope.ErrPoolOverlap) {
		response.Conflict(w, "地址范围与已启用的 DHCP 地址池重叠")
		return
	}
	if err != nil {
		response.InternalErrorWithLog(w, "创建失败", err)
		return
	}

	// The creation becomes revision 1, so the scope's history starts at the
	// pool it was made with rather than at the first edit.
	recordResourceCreation(r, configver.ResourceDHCPScope, sc.ID, configver.DHCPScopeContentFromScope(sc))

	response.Created(w, sc)
}

// GetDHCPScope retrieves a DHCP scope by ID.
func GetDHCPScope(w http.ResponseWriter, r *http.Request) {
	if DHCPServices == nil || DHCPServices.ScopeMgr == nil {
		response.InternalError(w, "DHCP服务未初始化")
		return
	}

	id := chi.URLParam(r, "id")
	if id == "" {
		response.BadRequest(w, "缺少作用域ID")
		return
	}

	sc, err := DHCPServices.ScopeMgr.GetScope(id)
	if err != nil {
		response.NotFound(w, err.Error())
		return
	}

	response.OK(w, sc)
}

// UpdateDHCPScope updates a DHCP scope.
func UpdateDHCPScope(w http.ResponseWriter, r *http.Request) {
	if DHCPServices == nil || DHCPServices.ScopeMgr == nil {
		response.InternalError(w, "DHCP服务未初始化")
		return
	}

	id := chi.URLParam(r, "id")
	if id == "" {
		response.BadRequest(w, "缺少作用域ID")
		return
	}

	var opts scope.ScopeOptions
	if err := json.NewDecoder(r.Body).Decode(&opts); err != nil {
		response.BadRequest(w, "无效的请求数据")
		return
	}

	// Validate subnet CIDR and range membership so user input errors are
	// reported as 400 instead of a 500 from the storage layer.
	if opts.Subnet != "" {
		_, ipNet, err := net.ParseCIDR(opts.Subnet)
		if err != nil {
			response.BadRequest(w, "子网格式无效，应为CIDR格式如 192.168.1.0/24")
			return
		}
		if opts.StartIP != "" && opts.EndIP != "" {
			startIP := net.ParseIP(opts.StartIP)
			endIP := net.ParseIP(opts.EndIP)
			if startIP == nil || endIP == nil {
				response.BadRequest(w, "起始/结束IP地址格式无效")
				return
			}
			if !ipNet.Contains(startIP) || !ipNet.Contains(endIP) {
				response.BadRequest(w, "起始/结束IP必须位于子网范围内")
				return
			}
		}
	}

	sc, err := DHCPServices.ScopeMgr.UpdateScope(id, opts)
	if errors.Is(err, scope.ErrPoolOverlap) {
		response.Conflict(w, "地址范围与已启用的 DHCP 地址池重叠")
		return
	}
	if err != nil {
		response.InternalErrorWithLog(w, "更新失败", err)
		return
	}

	response.OK(w, sc)
}

// DeleteDHCPScope deletes a DHCP scope.
func DeleteDHCPScope(w http.ResponseWriter, r *http.Request) {
	if DHCPServices == nil || DHCPServices.ScopeMgr == nil {
		response.InternalError(w, "DHCP服务未初始化")
		return
	}

	id := chi.URLParam(r, "id")
	if id == "" {
		response.BadRequest(w, "缺少作用域ID")
		return
	}

	if err := DHCPServices.ScopeMgr.DeleteScope(id); err != nil {
		response.InternalErrorWithLog(w, "删除失败", err)
		return
	}

	response.OK(w, map[string]string{"id": id})
}

// scopeUsage is the pool-occupancy view of one scope.
type scopeUsage struct {
	scope.Scope
	ActiveLeases       int    `json:"active_leases"`
	TotalAddresses     int    `json:"total_addresses"`
	HeldAddresses      int    `json:"held_addresses"`
	AvailableAddresses int    `json:"available_addresses"`
	ReservedAddresses  int    `json:"reserved_addresses"`
	UsageKnown         bool   `json:"usage_known"`
	SampledAt          string `json:"sampled_at,omitempty"`
}

// A missing or disabled pool has no current sample. Keep legacy numeric fields
// for older clients. New clients must check usage_known first.
func withScopeUsage(reader dhcpserver.LeaseReader, scopes []scope.Scope) []scopeUsage {
	out := make([]scopeUsage, 0, len(scopes))
	usage := map[string]lease.ScopeUsage{}
	if reader != nil {
		if rows, err := reader.ScopeUtilization(); err == nil {
			for _, u := range rows {
				usage[u.Scope] = u
			}
		}
	}
	now := time.Now().UTC().Format(time.RFC3339)
	for _, sc := range scopes {
		u, ok := usage[sc.ID]
		sample := scopeUsage{Scope: sc}
		if ok && u.Pool > 0 && sc.Enabled {
			sample.UsageKnown = true
			sample.SampledAt = now
			sample.ActiveLeases = u.Active
			sample.TotalAddresses = u.Pool
			sample.HeldAddresses = u.Held
			sample.ReservedAddresses = u.Reserved
			sample.AvailableAddresses = max(0, u.Pool-u.Held)
		}
		out = append(out, sample)
	}
	return out
}
