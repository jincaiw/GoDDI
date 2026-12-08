package v2handler

import (
	"net/http"
	"strings"

	"github.com/jincaiw/GoDDI/internal/api/handler"
)

// ResolverSettings is the v2 resolver view.
type ResolverSettings struct {
	Enabled          bool     `json:"enabled"`
	AllowedCidrs     []string `json:"allowedCidrs"`
	DNSSECValidation bool     `json:"dnssecValidation"`
	CacheEntries     int      `json:"cacheEntries"`
	ServeStale       bool     `json:"serveStale"`
	Revision         string   `json:"revision"`
}

// settingBool reads a boolean setting, falling back to the product default when
// the key is absent or unreadable. A missing setting is not an error here: the
// resolver is running with the default, and reporting a failure would hide the
// state that is actually in effect.
func settingBool(key string, fallback bool) bool {
	if handler.SystemServices == nil || handler.SystemServices.SettingsMgr == nil {
		return fallback
	}
	raw, err := handler.SystemServices.SettingsMgr.GetSetting(key)
	if err != nil {
		return fallback
	}
	return strings.EqualFold(strings.TrimSpace(raw), "true")
}

// GetResolver handles GET /api/v2/dns/resolver.
//
// The values are the ones in effect, not a configuration file's contents: a
// setting changed at runtime is reflected immediately, which is what an
// operator checking "is recursion on right now" needs.
func GetResolver(w http.ResponseWriter, r *http.Request) {
	if handler.DNSServices == nil || handler.DNSServices.DB == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "DNS services are not initialized")
		return
	}
	var cacheEntries int
	if handler.DNSServices.Cache != nil {
		cacheEntries = int(handler.DNSServices.Cache.Stats().Entries)
	}
	if cacheEntries < 0 {
		cacheEntries = 0
	}

	// The resolver's ACL is not persisted as a settings key in this release.
	// An empty list is reported rather than a fabricated one: a client that
	// reads this expects the zones the resolver actually answers for.
	writeV2JSON(w, http.StatusOK, ResolverSettings{
		Enabled:          settingBool("dns_recursion", true),
		AllowedCidrs:     []string{},
		DNSSECValidation: dnssecValidationInEffect(),
		CacheEntries:     cacheEntries,
		ServeStale:       settingBool("dns_cache_serve_stale", true),
		Revision:         "0",
	})
}

// dnssecValidationInEffect reports whether any authoritative zone is signed.
//
// The resolver has no separate validation switch: validation happens where a
// signed zone exists. Reporting "true" when no zone is signed would claim a
// protection that is not engaged.
func dnssecValidationInEffect() bool {
	if handler.DNSServices == nil || handler.DNSServices.DB == nil {
		return false
	}
	var n int
	if err := handler.DNSServices.DB.QueryRow(
		`SELECT COUNT(*) FROM dns_zones WHERE dnssec_enabled = 1`).Scan(&n); err != nil {
		return false
	}
	return n > 0
}

// GetClusterNodes handles GET /api/v2/cluster/nodes.
//
// The product does not expose a cluster node inventory: the v1 route is a 501
// stub and there is no table behind it. Returning an empty list would tell a
// client the cluster has no nodes, which is a different statement from "this
// build does not serve a node inventory". The route therefore reports 501 with
// a problem document, matching the v1 behaviour rather than inventing data.
func GetClusterNodes(w http.ResponseWriter, r *http.Request) {
	writeV2Error(w, http.StatusNotImplemented,
		"this build does not serve a cluster node inventory")
}

// The cluster inventory endpoints are declared by the contract but this
// single-node build has no authoritative peer facts behind them. Each route
// is mounted with its read permission so RBAC can refuse it before the
// handler, but a granted caller gets an explicit 501 rather than invented
// nodes, replication cursors or fence evidence.
func clusterNotServed(w http.ResponseWriter, r *http.Request) {
	writeV2Error(w, http.StatusNotImplemented,
		"this build does not serve authoritative cluster inventory")
}

func GetClusterNode(w http.ResponseWriter, r *http.Request)          { clusterNotServed(w, r) }
func GetClusterStatus(w http.ResponseWriter, r *http.Request)        { clusterNotServed(w, r) }
func GetClusterReplication(w http.ResponseWriter, r *http.Request)   { clusterNotServed(w, r) }
func GetClusterRiskRanges(w http.ResponseWriter, r *http.Request)    { clusterNotServed(w, r) }
func GetClusterFenceEvidence(w http.ResponseWriter, r *http.Request) { clusterNotServed(w, r) }
