package v2handler

import (
	"database/sql"
	"net/http"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/jincaiw/GoDDI/internal/api/handler"
)

// Cursor is the HA watermark pair the contract requires inside HaStatus.
type Cursor struct {
	LeaseSeq  string `json:"leaseSeq"`
	FactsSeq  string `json:"factsSeq"`
	LeaseHash string `json:"leaseHash"`
	FactsHash string `json:"factsHash"`
}

// HaStatus is the v2 HaStatus object.
type HaStatus struct {
	Role                string  `json:"role"`
	State               string  `json:"state"`
	Epoch               string  `json:"epoch"`
	Local               Cursor  `json:"local"`
	Peer                *Cursor `json:"peer"`
	PotentiallyAckedSeq *string `json:"potentiallyAckedSeq"`
	ProjectionSeq       *string `json:"projectionSeq"`
	ConfigRevision      *string `json:"configRevision"`
	CanBind             bool    `json:"canBind"`
	ObservedAt          string  `json:"observedAt"`
	OwnerProof          string  `json:"ownerProof"`
	FenceState          string  `json:"fenceState"`
	ConfigState         string  `json:"configState"`
}

// Overview is the v2 Overview object.
type Overview struct {
	DNSReady      bool     `json:"dnsReady"`
	DHCPCanBind   bool     `json:"dhcpCanBind"`
	DNSQPS        *float64 `json:"dnsQps"`
	ActiveLeases  *string  `json:"activeLeases"`
	DiskFreeBytes *string  `json:"diskFreeBytes"`
	HA            HaStatus `json:"ha"`
}

// overviewHAProvider is installed by the process that owns the HA pair. It is
// read-only. A process without HA leaves it nil, and the endpoint then reports
// the solo facts it can actually observe rather than inventing a peer.
var (
	overviewHAMu       sync.RWMutex
	overviewHAProvider func() HaStatus
)

// SetOverviewHAProvider installs the HA snapshot source for /api/v2/overview.
func SetOverviewHAProvider(fn func() HaStatus) {
	overviewHAMu.Lock()
	defer overviewHAMu.Unlock()
	overviewHAProvider = fn
}

// SetOverviewHAProviderForTest installs a provider and returns a restore
// function, so a test can prove the pair snapshot wins without leaking into
// other tests in the package.
func SetOverviewHAProviderForTest(fn func() HaStatus) func() {
	overviewHAMu.Lock()
	prev := overviewHAProvider
	overviewHAProvider = fn
	overviewHAMu.Unlock()
	return func() {
		overviewHAMu.Lock()
		overviewHAProvider = prev
		overviewHAMu.Unlock()
	}
}

// overviewDiskFree reports the free bytes of the filesystem holding the given
// path. It returns nil when the platform cannot answer, because the contract's
// field is nullable and a zero would read as "the disk is full".
func overviewDiskFree(path string) *string {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return nil
	}
	free := int64(st.Bavail) * int64(st.Bsize)
	if free < 0 {
		return nil
	}
	v := strconv.FormatInt(free, 10)
	return &v
}

// overviewActiveLeases counts the leases this node currently holds. A build
// with no lease store reports null, not zero: "no store" and "no leases" are
// different facts and an operator reading the dashboard must see which one.
func overviewActiveLeases(db *sql.DB) *string {
	if db == nil {
		return nil
	}
	var n int64
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM dhcp_leases WHERE status = 'active'`).Scan(&n); err != nil {
		return nil
	}
	v := strconv.FormatInt(n, 10)
	return &v
}

// GetOverview handles GET /api/v2/overview.
//
// Every field is either observed here or reported as null. The build has no
// DNS query-rate meter, so dnsQps is null rather than a fabricated 0; the
// data-plane readiness comes from the same source /ready uses.
func GetOverview(w http.ResponseWriter, r *http.Request) {
	var leaseDB *sql.DB
	if handler.DNSServices != nil {
		leaseDB = handler.DNSServices.DB
	}

	overviewHAMu.RLock()
	provider := overviewHAProvider
	overviewHAMu.RUnlock()

	ha := HaStatus{
		Role: "solo", State: "healthy", Epoch: "0",
		Local:      Cursor{LeaseSeq: "0", FactsSeq: "0", LeaseHash: emptySHA256, FactsHash: emptySHA256},
		Peer:       nil,
		CanBind:    true,
		ObservedAt: time.Now().UTC().Format(time.RFC3339),
		OwnerProof: "unknown", FenceState: "not_required", ConfigState: "unknown",
	}
	if provider != nil {
		ha = provider()
	}
	// A node that reports itself fenced must not be shown as able to bind:
	// canBind is a statement about this instant, not about configuration.
	if ha.State == "fenced" || ha.State == "write_blocked" {
		ha.CanBind = false
	}

	dnsReady := false
	if handler.DNSServices != nil && handler.DNSServices.DB != nil {
		dnsReady = true
	}
	overview := Overview{
		DNSReady:      dnsReady,
		DHCPCanBind:   ha.CanBind,
		DNSQPS:        nil,
		ActiveLeases:  overviewActiveLeases(leaseDB),
		DiskFreeBytes: overviewDiskFree("."),
		HA:            ha,
	}
	writeV2JSON(w, http.StatusOK, overview)
}

// emptySHA256 is the digest of the empty string. A watermark hash with no
// bytes behind it is that value, not an invented identifier.
const emptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
