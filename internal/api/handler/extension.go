package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sync"

	"github.com/go-chi/chi/v5"
	"github.com/jincaiw/GoDDI/internal/api/response"
	"github.com/jincaiw/GoDDI/internal/config"
)

// --- Extension Point API Handlers ---
// SSO / Cluster / Apps remain extension stubs (501); the DoT/DoH/DoQ
// listeners below are implemented in configureListener.

func notImplementedExtension(w http.ResponseWriter) {
	response.NotImplemented(w, "此功能将在后续版本中提供")
}

// --- DNS Encryption Listeners ---

// listenerSettingKeys maps listener kind -> persisted setting key.
var listenerSettingKeys = map[string]string{
	"dot": "dns_dot_config",
	"doh": "dns_doh_config",
	"doq": "dns_doq_config",
}

// configureListener is the shared implementation behind ConfigureDoT and
// ConfigureDoH. It validates the request, persists the config as a JSON
// setting, and hot-restarts the listener.
func configureListener(w http.ResponseWriter, r *http.Request, kind string) {
	if DNSServices == nil || DNSServices.DNSServer == nil || SystemServices == nil || SystemServices.SettingsMgr == nil {
		response.InternalError(w, "DNS服务未初始化")
		return
	}

	var req config.DNSListenerTLSConfig
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.BadRequest(w, "无效的请求数据")
		return
	}

	if req.Enabled {
		if req.Address == "" {
			response.BadRequest(w, "启用监听时必须提供监听地址")
			return
		}
		if req.CertFile == "" || req.KeyFile == "" {
			response.BadRequest(w, "TLS 监听必须提供证书与私钥文件路径")
			return
		}
		for _, f := range []string{req.CertFile, req.KeyFile} {
			if _, err := os.Stat(f); err != nil {
				response.BadRequest(w, fmt.Sprintf("TLS 文件不可访问: %s", f))
				return
			}
		}
	}

	// Apply the runtime replacement first. Persist only after success so an
	// unusable address or certificate cannot survive a restart as the active
	// configuration.
	if err := DNSServices.DNSServer.ApplyListenerConfig(kind, req); err != nil {
		response.InternalErrorWithLog(w, "监听器替换失败；原配置保持生效", err)
		return
	}

	payload, err := json.Marshal(req)
	if err != nil {
		response.InternalError(w, "序列化监听配置失败")
		return
	}
	settingKey := listenerSettingKeys[kind]
	if err := SystemServices.SettingsMgr.SetSetting(settingKey, string(payload), kind+" listener config"); err != nil {
		response.InternalErrorWithLog(w, "监听器已切换，但保存配置失败；请重试以确保重启后保留", err)
		return
	}

	response.OKWithMessage(w, "监听配置已更新", map[string]any{"kind": kind, "enabled": req.Enabled})
}

// ConfigureDoT handles PUT /api/v1/dns/listeners/dot
func ConfigureDoT(w http.ResponseWriter, r *http.Request) {
	configureListener(w, r, "dot")
}

// ConfigureDoH handles PUT /api/v1/dns/listeners/doh
func ConfigureDoH(w http.ResponseWriter, r *http.Request) {
	configureListener(w, r, "doh")
}

// ConfigureDoQ handles PUT /api/v1/dns/listeners/doq (RFC 9250 listener).
func ConfigureDoQ(w http.ResponseWriter, r *http.Request) {
	configureListener(w, r, "doq")
}

// --- SSO ---

// GetSSOSettings handles GET /api/v1/sso
func GetSSOSettings(w http.ResponseWriter, r *http.Request) {
	notImplementedExtension(w)
}

// UpdateSSOSettings handles PUT /api/v1/sso
func UpdateSSOSettings(w http.ResponseWriter, r *http.Request) {
	notImplementedExtension(w)
}

// --- Cluster ---

// GetClusterNodes handles GET /api/v1/cluster
func GetClusterNodes(w http.ResponseWriter, r *http.Request) {
	notImplementedExtension(w)
}

// AddClusterNode handles POST /api/v1/cluster
func AddClusterNode(w http.ResponseWriter, r *http.Request) {
	notImplementedExtension(w)
}

// --- App Marketplace ---

// ListAppsHandler handles GET /api/v1/apps
func ListAppsHandler(w http.ResponseWriter, r *http.Request) {
	notImplementedExtension(w)
}

// InstallAppHandler handles POST /api/v1/apps/{id}/install
func InstallAppHandler(w http.ResponseWriter, r *http.Request) {
	_ = chi.URLParam(r, "id")
	notImplementedExtension(w)
}

// --- DHCP HA ---

// dhcpHAStatusProvider is installed by the process that owns the HA pair. It
// is a read-only snapshot: the API never mutates HA state, and the peer token
// and other secrets are never exposed. A process without HA reports
// ha_enabled=false rather than a 501 -- the absence of HA is a fact, not a
// missing feature.
var (
	dhcpHAStatusMu       sync.RWMutex
	dhcpHAStatusProvider func() map[string]any
)

// RegisterDHCPHAStatusProvider installs the read-only HA status source. It is
// called once during wiring, before any request can arrive.
func RegisterDHCPHAStatusProvider(fn func() map[string]any) {
	dhcpHAStatusMu.Lock()
	defer dhcpHAStatusMu.Unlock()
	dhcpHAStatusProvider = fn
}

// GetDHCPHAConfig handles GET /api/v1/dhcp/ha: the same role/state/sequence
// facts `goddi ha status` prints and `/ready` uses, as a read-only API.
func GetDHCPHAConfig(w http.ResponseWriter, r *http.Request) {
	response.OK(w, DHCPHASnapshot())
}

// DHCPHASnapshot reads the same local runtime facts for both API versions.
func DHCPHASnapshot() map[string]any {
	dhcpHAStatusMu.RLock()
	provider := dhcpHAStatusProvider
	dhcpHAStatusMu.RUnlock()
	if provider == nil {
		return map[string]any{
			"ha_enabled": false,
			"role":       "standalone",
			"state":      "disabled",
		}
	}
	return provider()
}
