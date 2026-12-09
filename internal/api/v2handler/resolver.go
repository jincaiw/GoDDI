package v2handler

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/facts"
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

// soloHaStatus reports the facts this build can actually observe about its own
// HA position: it is a solo node, so there is no peer, no fence and no
// potentially-acked sequence. The cursor fields come from the facts chain tip
// store when a store is wired, and are the empty-chain values otherwise — the
// same rule /api/v2/overview already applies. When the process installs an HA
// provider (a real pair), that provider's snapshot wins, so this endpoint can
// never disagree with the dashboard about the same instant.
func soloHaStatus() HaStatus {
	overviewHAMu.RLock()
	provider := overviewHAProvider
	overviewHAMu.RUnlock()
	if provider != nil {
		return provider()
	}
	local := Cursor{LeaseSeq: "0", FactsSeq: "0", LeaseHash: emptySHA256, FactsHash: emptySHA256}
	if handler.DNSServices != nil && handler.DNSServices.DB != nil {
		store := facts.NewChainTipStore(handler.DNSServices.DB)
		// The watermark pair mirrors the two fact consumers this build runs:
		// DNS facts and IPAM facts. A domain whose chain has not advanced yet
		// keeps the empty-chain values rather than pretending to a cursor it
		// has never written.
		for _, dom := range []string{"dns:hash_chain", "ipam:hash_chain"} {
			tip, err := store.Load(context.Background(), dom)
			if err != nil || tip.Tip == "" {
				continue
			}
			if dom == "dns:hash_chain" {
				local.FactsSeq = strconv.FormatInt(tip.Epoch, 10)
				local.FactsHash = tip.Tip
			} else {
				local.LeaseSeq = strconv.FormatInt(tip.Epoch, 10)
				local.LeaseHash = tip.Tip
			}
		}
	}
	return HaStatus{
		Role: "solo", State: "healthy", Epoch: "0",
		Local:      local,
		Peer:       nil,
		CanBind:    true,
		ObservedAt: time.Now().UTC().Format(time.RFC3339),
		OwnerProof: "unknown", FenceState: "not_required", ConfigState: "unknown",
	}
}

// GetClusterStatus handles GET /api/v2/cluster/status.
//
// A solo node has real facts to report: its role, its own watermark cursor and
// the absence of a peer. Reporting 501 here would hide a healthy solo
// deployment behind "not implemented", which is a different statement.
func GetClusterStatus(w http.ResponseWriter, r *http.Request) {
	writeV2JSON(w, http.StatusOK, soloHaStatus())
}

// GetClusterReplication handles GET /api/v2/cluster/replication-status. A solo
// node has nothing to replicate and reports the same solo facts; the peer
// cursor stays null so a client can tell "solo" from "paired but stale".
func GetClusterReplication(w http.ResponseWriter, r *http.Request) {
	writeV2JSON(w, http.StatusOK, soloHaStatus())
}

// The remaining inventory endpoints stay 501: a node list, risk ranges and
// fence evidence all describe a pair this build does not have, and an empty
// list would claim "the cluster has no nodes" rather than "no inventory".
func clusterNotServed(w http.ResponseWriter, r *http.Request) {
	writeV2Error(w, http.StatusNotImplemented,
		"this build does not serve authoritative cluster inventory")
}

func GetClusterNode(w http.ResponseWriter, r *http.Request)          { clusterNotServed(w, r) }
func GetClusterRiskRanges(w http.ResponseWriter, r *http.Request)    { clusterNotServed(w, r) }
func GetClusterFenceEvidence(w http.ResponseWriter, r *http.Request) { clusterNotServed(w, r) }
