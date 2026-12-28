package handler

import (
	"database/sql"
	"github.com/jincaiw/GoDDI/internal/auth"
	"github.com/jincaiw/GoDDI/internal/dhcp/lease"
	"github.com/jincaiw/GoDDI/internal/rbac"
	"net/http"
	"sync"

	"github.com/jincaiw/GoDDI/internal/api/response"
	"github.com/jincaiw/GoDDI/internal/backup"
	"github.com/jincaiw/GoDDI/internal/metrics"
	"github.com/jincaiw/GoDDI/internal/system"
	"github.com/jincaiw/GoDDI/internal/task"
)

// SystemServices holds references to all system-level service components.
var SystemServices *SystemServiceContainer

// systemInitOnce ensures SystemServices is initialized exactly once.
var systemInitOnce sync.Once

// SystemServiceContainer holds references to system service components.
type SystemServiceContainer struct {
	DB                 *sql.DB
	SettingsMgr        *system.Manager
	BackupMgr          *backup.Manager
	TaskMgr            *task.Manager
	Version            string
	ReloadAfterRestore func() error
}

// InitSystemServices initializes the system service container for API handlers.
func InitSystemServices(svc *SystemServiceContainer) {
	systemInitOnce.Do(func() {
		SystemServices = svc
	})
}

// --- Dashboard Handlers ---

// GetDashboard handles GET /api/v1/dashboard
func GetDashboard(mgr *rbac.RBACManager) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if SystemServices == nil || SystemServices.DB == nil {
			response.InternalError(w, "系统服务未初始化")
			return
		}

		access := metrics.DashboardAccess{IPAM: CanRead(r, mgr, "ipam")}
		if CanRead(r, mgr, "dhcp") && DHCPServices != nil && DHCPServices.LeaseMgr != nil {
			access.LowestFree = func() (*metrics.PoolHeadroom, error) {
				usage, err := DHCPServices.LeaseMgr.ScopeUtilization()
				if err != nil {
					return nil, err
				}
				var low *metrics.PoolHeadroom
				for _, u := range usage {
					n := max(0, u.Pool-u.Held)
					if u.Pool > 0 && (low == nil || n < low.Available) {
						low = &metrics.PoolHeadroom{ID: u.Scope, Name: u.Name, Total: u.Pool, Available: n}
					}
				}
				return low, nil
			}
			access.CountActive = func() (int64, error) {
				_, count, err := DHCPServices.LeaseMgr.ListLeases(lease.LeaseFilter{Status: lease.LeaseStatusActive, PageSize: 1})
				return count, err
			}
		}
		metrics.DashboardDataHandler(SystemServices.DB, SystemServices.Version, access)(w, r)
	}
}

// CanRead honors both token scope and the current role. Optional parts of
// combined read models must never exceed access to the underlying resource.
func CanRead(r *http.Request, mgr *rbac.RBACManager, resource string) bool {
	if mgr == nil {
		return false
	}
	if t := rbac.GetAPIToken(r.Context()); t != nil && !auth.TokenScopeAllows(t.Scope, resource, "read") {
		return false
	}
	allowed, err := mgr.CheckPermission(rbac.GetUserID(r.Context()), resource, "read")
	return err == nil && allowed
}
