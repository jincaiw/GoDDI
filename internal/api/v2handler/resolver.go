package v2handler

import (
	"context"
	"database/sql"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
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

// The remaining inventory endpoints stay 501: risk ranges and fence evidence
// describe a pair this build does not have, and an empty list would claim the
// pair has no risk ranges rather than that there is no inventory.
func clusterNotServed(w http.ResponseWriter, r *http.Request) {
	writeV2Error(w, http.StatusNotImplemented,
		"this build does not serve authoritative cluster inventory")
}

func GetClusterRiskRanges(w http.ResponseWriter, r *http.Request)    { clusterNotServed(w, r) }
func GetClusterFenceEvidence(w http.ResponseWriter, r *http.Request) { clusterNotServed(w, r) }

// clusterNode is the contract's Node object.
//
// The schema is closed (additionalProperties: false), so this struct is the
// whole of what may be written.
type clusterNode struct {
	ID                     string `json:"id"`
	Role                   string `json:"role"`
	Address                string `json:"address"`
	CertificateFingerprint string `json:"certificateFingerprint"`
	Revision               string `json:"revision"`
}

// GetClusterNodes handles GET /api/v2/cluster/nodes.
//
// The inventory comes from the cluster_nodes table, which this build has and a
// deployment may populate. A row whose id is not a UUID cannot be represented in
// the contract's Node schema, so it is skipped and logged rather than emitted as
// a body every client would reject -- and rather than being silently rewritten
// into an identifier it does not have.
//
// certificateFingerprint is the peer certificate this build can actually
// observe. A solo deployment observes none, so it answers with the empty string,
// which the schema permits: an absent fingerprint is a fact, while a fabricated
// one would be a lie about identity.
func GetClusterNodes(w http.ResponseWriter, r *http.Request) {
	db := clusterControlDB()
	if db == nil {
		writeV2Error(w, http.StatusServiceUnavailable,
			"the control database is not available to this process")
		return
	}
	items, err := readClusterNodes(db, "")
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading the cluster node inventory failed")
		return
	}
	writeV2JSON(w, http.StatusOK, map[string]any{
		"items":      items,
		"nextCursor": nil,
	})
}

// GetClusterNode handles GET /api/v2/cluster/nodes/{id}.
func GetClusterNode(w http.ResponseWriter, r *http.Request) {
	db := clusterControlDB()
	if db == nil {
		writeV2Error(w, http.StatusServiceUnavailable,
			"the control database is not available to this process")
		return
	}
	id := chi.URLParam(r, "id")
	if id == "" {
		// Unreachable through the mounted route, which always supplies the
		// parameter; a caller that reaches this handler without one cannot
		// identify a resource, and answering with the whole list would be wrong.
		writeV2Error(w, http.StatusBadRequest, "no node id in the request")
		return
	}
	items, err := readClusterNodes(db, id)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading the cluster node inventory failed")
		return
	}
	if len(items) == 0 {
		writeV2Error(w, http.StatusNotFound, "no cluster node with that id")
		return
	}
	writeV2JSON(w, http.StatusOK, items[0])
}

// clusterControlDB returns the control database the inventory is read from.
//
// The system services container is what serve.go wires with the control DB, and
// the draft service carries the same database where it is installed; preferring
// the container keeps this handler working in the same process shapes the other
// read endpoints work in.
func clusterControlDB() *sql.DB {
	if handler.SystemServices != nil && handler.SystemServices.DB != nil {
		return handler.SystemServices.DB
	}
	return controlDBForDrafts()
}

// readClusterNodes returns the node inventory, optionally narrowed to one id.
func readClusterNodes(db *sql.DB, onlyID string) ([]clusterNode, error) {
	query := `SELECT id, role, address FROM cluster_nodes`
	args := []any{}
	if onlyID != "" {
		query += ` WHERE id = ?`
		args = append(args, onlyID)
	}
	query += ` ORDER BY id`
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]clusterNode, 0, 4)
	for rows.Next() {
		var id, role, address string
		if err := rows.Scan(&id, &role, &address); err != nil {
			return nil, err
		}
		if _, err := uuid.Parse(id); err != nil {
			slog.Warn("cluster node row has an id the contract cannot represent; skipping",
				"id", id)
			continue
		}
		items = append(items, clusterNode{
			ID: id, Role: role, Address: address,
			CertificateFingerprint: "",
			// This build keeps no revision counter for an inventory row, and the
			// contract requires a canonical decimal. Zero says "none recorded"
			// instead of inventing a version number.
			Revision: "0",
		})
	}
	return items, rows.Err()
}
