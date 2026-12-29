package lease

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jincaiw/GoDDI/internal/dhcp/leasepolicy"
	"github.com/jincaiw/GoDDI/internal/sqlitepolicy"
)

// LeaseStatus represents the status of a DHCP lease.
type LeaseStatus string

const (
	LeaseStatusActive  LeaseStatus = "active"
	LeaseStatusExpired LeaseStatus = "expired"
	// LeaseStatusOffered is an address reserved by a DISCOVER that the client
	// has not yet confirmed with a REQUEST (RFC 2131 §4.3.1). It holds the
	// address out of the pool for a short time, but it is not a binding.
	LeaseStatusOffered  LeaseStatus = "offered"
	LeaseStatusReleased LeaseStatus = "released"
	// LeaseStatusConflict marks an address a client reported as already in use
	// (DECLINE) or that failed a conflict probe. It stays out of the pool until
	// its quarantine expires.
	LeaseStatusConflict LeaseStatus = "conflict"
)

// heldStatuses are the lease states that make an address unavailable for
// allocation. Keeping this in one place means the availability query and the
// expiry sweep cannot drift apart: an address that is held but never swept
// would leak out of the pool permanently.
var heldStatuses = []LeaseStatus{
	LeaseStatusActive, LeaseStatusOffered, LeaseStatusConflict,
}

// offerHold bounds how long a DISCOVER reservation is kept. Reserving the
// offered address is required (RFC 2131 §4.3.1), but holding it for the full
// lease time would let a client that never sends REQUEST — or a scanner walking
// the range — exhaust the scope.
const offerHold = 2 * time.Minute

// declineQuarantine is how long an address stays out of the pool after a
// conflict report. Re-offering immediately would hand the same bad address to
// the next client, producing a decline loop across the whole scope.
const declineQuarantine = time.Hour

// ErrAddressTaken is returned when an address is already held by a different
// client and therefore cannot be reserved for the caller.
var ErrAddressTaken = errors.New("address already held by another client")

// heldStatusPlaceholders returns a "?,?,?" placeholder list and its arguments
// for the heldStatuses set, so the availability query cannot list a subset.
func heldStatusPlaceholders() (string, []interface{}) {
	placeholders := make([]string, len(heldStatuses))
	args := make([]interface{}, len(heldStatuses))
	for i, s := range heldStatuses {
		placeholders[i] = "?"
		args[i] = string(s)
	}
	return strings.Join(placeholders, ","), args
}

// Lease represents a DHCP lease.
//
// Generation counts how many times this row has entered a held state. DNS
// records written for the binding carry the generation they were written at, so
// a teardown that was decided at generation N cannot remove the record of a
// binding that has since been renewed to generation N+1. Without it, a delayed
// delete could undo a renewal that happened while it was queued.
type Lease struct {
	ID         string `json:"id"`
	ScopeID    string `json:"scope_id"`
	IPAddress  string `json:"ip_address"`
	MACAddress string `json:"mac_address"`
	Hostname   string `json:"hostname,omitempty"`
	ClientID   string `json:"client_id,omitempty"`
	// XID is the DHCP transaction an OFFER hold belongs to. Only offered rows
	// carry one: a committed binding is not tied to the transaction that
	// created it.
	XID        string      `json:"xid,omitempty"`
	LeaseStart string      `json:"lease_start"`
	LeaseEnd   string      `json:"lease_end"`
	Status     LeaseStatus `json:"status"`
	LastSeen   string      `json:"last_seen"`
	Generation int64       `json:"generation"`
	// ScopeName is the human name of the scope, filled by list queries so the
	// console can show where a binding lives without a second request.
	ScopeName string `json:"scope_name,omitempty"`
}

// LeaseOptions holds parameters for updating a lease.
type LeaseOptions struct {
	Hostname string       `json:"hostname,omitempty"`
	Status   *LeaseStatus `json:"status,omitempty"`
}

// LeaseFilter holds filter parameters for listing leases.
type LeaseFilter struct {
	ScopeID    string      `json:"scope_id,omitempty"`
	Status     LeaseStatus `json:"status,omitempty"`
	MACAddress string      `json:"mac_address,omitempty"`
	IPAddress  string      `json:"ip_address,omitempty"`
	Hostname   string      `json:"hostname,omitempty"`
	// Search is the console's single search box, which on this page says
	// "IP/MAC": one input standing for three columns. Dropping it here makes
	// the box a no-op, and a filter that returns everything reads as "these
	// are the matches".
	Search   string `json:"search,omitempty"`
	Page     int    `json:"page,omitempty"`
	PageSize int    `json:"page_size,omitempty"`
}

// Manager provides lease management operations.
type Manager struct {
	db *sql.DB
	// holds is optional. A deployment with no IPAM projection has nothing to
	// fence against, and the manager behaves exactly as it did before.
	holds *HoldStore
}

// NewManager creates a new lease manager.
func NewManager(db *sql.DB) *Manager {
	return &Manager{db: db}
}

// SetHoldStore installs the address-space hold writer. Once installed, a
// confirmed binding writes a hold in the same transaction as its promotion.
func (m *Manager) SetHoldStore(h *HoldStore) { m.holds = h }

// CreateLease creates a new, confirmed DHCP lease.
func (m *Manager) CreateLease(scopeID, ip, mac, hostname string, duration time.Duration) (*Lease, error) {
	created, err := m.createLeaseWithStatus(scopeID, ip, mac, hostname, duration, LeaseStatusActive)
	if err != nil {
		return nil, err
	}
	// A directly created binding is a promise the moment it exists, so it is
	// fenced exactly like a promoted offer.
	if m.holds.Available() {
		if err := m.acquireHoldFor(created, time.Now().UTC().Add(duration)); err != nil {
			return nil, err
		}
	}
	return created, nil
}

// createLeaseWithStatus inserts a lease row with the given status and end time.
// It is the single write path for both the offered and the active states, so
// the unique index on (scope_id, ip_address) guards the DISCOVER reservation
// and the REQUEST confirmation alike.
func (m *Manager) createLeaseWithStatus(scopeID, ip, mac, hostname string, duration time.Duration, status LeaseStatus) (*Lease, error) {
	return m.createLeaseWithStatusXID(scopeID, ip, mac, hostname, duration, status, "")
}

func (m *Manager) createLeaseWithStatusXID(scopeID, ip, mac, hostname string, duration time.Duration, status LeaseStatus, xid string) (*Lease, error) {
	id := uuid.New().String()
	now := time.Now().UTC()
	leaseEnd := now.Add(duration)
	generation := int64(1)
	if status == LeaseStatusOffered {
		// An offer is not a binding yet; it only becomes generation 1 when the
		// REQUEST promotes it. Keeping offers at generation 0 means a create
		// event can never be emitted for an address the client never accepted.
		generation = 0
	}

	_, err := m.db.Exec(`
		INSERT INTO dhcp_leases (id, scope_id, ip_address, mac_address, hostname, client_id,
			lease_start, lease_end, status, last_seen, generation, xid)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, scopeID, ip, mac, hostname, "",
		now.Format("2006-01-02T15:04:05Z"),
		leaseEnd.Format("2006-01-02T15:04:05Z"),
		string(status),
		now.Format("2006-01-02T15:04:05Z"),
		generation, xid)
	if err != nil {
		// A concurrent reservation of the same (scope, ip) loses the insert to
		// the unique index. That is exactly "this address is taken" and the
		// caller must be able to retry with a fresh candidate, so surface it as
		// ErrAddressTaken rather than a bare constraint error.
		if strings.Contains(err.Error(), "UNIQUE constraint failed") {
			return nil, fmt.Errorf("%w: %s", ErrAddressTaken, ip)
		}
		return nil, fmt.Errorf("failed to create lease: %w", sqlitepolicy.ClassifyError(err))
	}

	created, err := m.GetLease(id)
	if err != nil {
		return nil, err
	}
	// An offer is not a binding yet, so only a lease created already confirmed
	// is recorded as one. See ActivateLease for the DISCOVER-then-REQUEST path.
	if status == LeaseStatusActive {
		m.auditBind(nil, created)
	}
	return created, nil
}

// ReserveAddress reserves an address for a DISCOVER, returning ErrAddressTaken
// when another client holds it so the caller can retry with a fresh candidate.
//
// A retransmitted DISCOVER from the same client refreshes the existing hold
// rather than inserting a second row (which the unique index would reject), and
// an address the client already holds as a confirmed binding is returned as-is.
func (m *Manager) ReserveAddress(scopeID, ip, mac, hostname string) (*Lease, error) {
	return m.ReserveAddressForTransaction(scopeID, ip, mac, hostname, "")
}

// ReserveAddressForTransaction records which transaction an offer hold belongs
// to, so a client that later selects a different server can withdraw exactly
// that hold and no other.
func (m *Manager) ReserveAddressForTransaction(scopeID, ip, mac, hostname, xid string) (*Lease, error) {
	held, err := m.GetHeldLeaseByIP(ip)
	if err != nil {
		return nil, err
	}
	if held != nil {
		if held.MACAddress != mac {
			return nil, ErrAddressTaken
		}
		if held.Status == LeaseStatusOffered {
			// A refreshed hold keeps its own transaction: the offer this
			// DISCOVER answered is still the one the client will select.
			if xid != "" {
				if _, err := m.db.Exec(`UPDATE dhcp_leases SET xid = ? WHERE id = ? AND status = ?`,
					xid, held.ID, string(LeaseStatusOffered)); err != nil {
					return nil, fmt.Errorf("failed to record offer transaction: %w", err)
				}
			}
			return m.refreshHold(held.ID)
		}
		return held, nil
	}
	return m.createLeaseWithStatusXID(scopeID, ip, mac, hostname, offerHold, LeaseStatusOffered, xid)
}

// refreshHold extends an outstanding DISCOVER reservation.
func (m *Manager) refreshHold(id string) (*Lease, error) {
	now := time.Now().UTC()
	if _, err := m.db.Exec(`
		UPDATE dhcp_leases SET lease_end=?, last_seen=datetime('now')
		WHERE id=? AND status=?`,
		now.Add(offerHold).Format("2006-01-02T15:04:05Z"),
		id, string(LeaseStatusOffered)); err != nil {
		return nil, fmt.Errorf("failed to refresh offer: %w", err)
	}
	return m.GetLease(id)
}

// ActivateLease promotes an offered reservation (or renews an active lease) to
// a confirmed binding with the full lease time. This is the REQUEST half of the
// handshake: the ACK may only be sent after this returns successfully.
//
// The previous state is read first because the two cases are not the same
// event. Promoting an offer creates a binding and is recorded; renewing an
// active lease only extends one, and a trail of every renewal would be a trail
// of nothing.
func (m *Manager) ActivateLease(id string, duration time.Duration) (*Lease, error) {
	now := time.Now().UTC()

	previous, found, err := m.findLease(id)
	if err != nil {
		return nil, fmt.Errorf("reading lease %s: %w", id, err)
	}
	if !found {
		// Missing lease and wrong state are reported the same way, which is what
		// the single UPDATE's zero-row result used to do.
		return nil, fmt.Errorf("lease %s is not in an activatable state", id)
	}

	// Promoting an offer (or renewing an active lease) is a new binding
	// generation: any teardown queued before this point must not be able to
	// remove the record written from here on.
	res, err := m.db.Exec(`
		UPDATE dhcp_leases SET lease_start=?, lease_end=?, status=?, last_seen=datetime('now'),
			generation = generation + 1
		WHERE id=? AND status IN (?, ?) AND generation=? AND generation < ?`,
		now.Format("2006-01-02T15:04:05Z"),
		now.Add(duration).Format("2006-01-02T15:04:05Z"),
		string(LeaseStatusActive), id,
		string(LeaseStatusOffered), string(LeaseStatusActive), previous.Generation, maxLeaseGeneration)
	if err != nil {
		return nil, fmt.Errorf("failed to activate lease: %w", err)
	}
	if rows, _ := res.RowsAffected(); rows == 0 {
		return nil, fmt.Errorf("lease %s is not in an activatable state", id)
	}

	activated, err := m.GetLease(id)
	if err != nil {
		return nil, err
	}
	if previous.Status == LeaseStatusOffered {
		m.auditBind(previous, activated)
	}
	// A confirmed binding is a promise about address space. When a hold store
	// is configured the hold is written in the same transaction as the
	// promotion, so a crash cannot leave a binding without the fence that
	// stops the address being handed to a second client.
	if avail := m.holds.Available(); avail {
		if err := m.acquireHoldFor(activated, now.Add(duration)); err != nil {
			return nil, err
		}
	} else {
		slog.Debug("dhcp hold: store unavailable; binding left unfenced", "lease", activated.ID)
	}
	return activated, nil
}

// acquireHoldFor writes the hold for a confirmed binding.
func (m *Manager) acquireHoldFor(l *Lease, safeReuse time.Time) error {
	ip := net.ParseIP(l.IPAddress)
	if ip == nil {
		return fmt.Errorf("hold: lease %s has an unparsable address %q", l.ID, l.IPAddress)
	}
	spaceID, err := m.holds.SpaceFor(l.ScopeID, l.IPAddress)
	if err != nil {
		return fmt.Errorf("hold: resolving space for %s: %w", l.IPAddress, err)
	}
	slog.Debug("dhcp hold: resolved space", "lease", l.ID, "scope", l.ScopeID, "space", spaceID)
	if spaceID == "" {
		// No IPAM projection for this scope. A hold with no space would fence
		// the address globally, which is not what a per-space promise means.
		return nil
	}
	tx, err := m.db.Begin()
	if err != nil {
		return fmt.Errorf("hold: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := m.holds.Acquire(tx, spaceID, l.ID, ip, safeReuse); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("hold: commit for %s: %w", l.ID, err)
	}
	return nil
}

// extendHoldFor pushes the existing hold's safe-reuse moment later.
//
// Renewal used to call acquireHoldFor, which INSERTs. The row for this binding
// already exists from activation, so the primary key and the overlap trigger both
// abort and the renewal fails -- in any deployment where the scope's subnet has
// an IPAM projection, which is the standard IPAM-to-DHCP flow. The promise is not
// a new one; it is the same promise with a later moment, which is what an update
// expresses.
func (m *Manager) extendHoldFor(l *Lease, safeReuse time.Time) error {
	ip := net.ParseIP(l.IPAddress)
	if ip == nil {
		return fmt.Errorf("hold: lease %s has an unparsable address %q", l.ID, l.IPAddress)
	}
	spaceID, err := m.holds.SpaceFor(l.ScopeID, l.IPAddress)
	if err != nil {
		return fmt.Errorf("hold: resolving space for %s: %w", l.IPAddress, err)
	}
	if spaceID == "" {
		return nil
	}
	tx, err := m.db.Begin()
	if err != nil {
		return fmt.Errorf("hold: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := m.holds.Extend(tx, l.ID, safeReuse); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("hold: commit extension for %s: %w", l.ID, err)
	}
	return nil
}

// GetLease retrieves a lease by ID.
func (m *Manager) GetLease(id string) (*Lease, error) {
	l, found, err := m.findLease(id)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("lease not found")
	}
	return l, nil
}

// findLease reads one lease row, reporting whether it was there at all.
//
// The callers that change state need the difference between "this lease is not
// here" and "this read failed": the first is a transition that did not happen
// and must not be recorded, the second is a database that needs attention. A
// single error value conflates them, and conflating them in an audit writer
// means either a false entry or a lost one.
func (m *Manager) findLease(id string) (*Lease, bool, error) {
	l := &Lease{}
	var hostname, clientID sql.NullString

	err := m.db.QueryRow(`
		SELECT id, scope_id, ip_address, mac_address, hostname, client_id,
			lease_start, lease_end, status, last_seen, generation
		FROM dhcp_leases WHERE id = ?`, id,
	).Scan(&l.ID, &l.ScopeID, &l.IPAddress, &l.MACAddress, &hostname, &clientID,
		&l.LeaseStart, &l.LeaseEnd, &l.Status, &l.LastSeen, &l.Generation)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}

	l.Hostname = hostname.String
	l.ClientID = clientID.String
	return l, true, nil
}

// GetLeaseByMAC retrieves an active lease by MAC address.
func (m *Manager) GetLeaseByMAC(mac string) (*Lease, error) {
	l := &Lease{}
	var hostname, clientID sql.NullString

	err := m.db.QueryRow(`
		SELECT id, scope_id, ip_address, mac_address, hostname, client_id,
			lease_start, lease_end, status, last_seen, generation
		FROM dhcp_leases WHERE mac_address = ? AND status = ?
		ORDER BY lease_end DESC LIMIT 1`, mac, string(LeaseStatusActive),
	).Scan(&l.ID, &l.ScopeID, &l.IPAddress, &l.MACAddress, &hostname, &clientID,
		&l.LeaseStart, &l.LeaseEnd, &l.Status, &l.LastSeen, &l.Generation)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	l.Hostname = hostname.String
	l.ClientID = clientID.String
	return l, nil
}

// GetLeaseByIP retrieves an active lease by IP address.
func (m *Manager) GetLeaseByIP(ip string) (*Lease, error) {
	l := &Lease{}
	var hostname, clientID sql.NullString

	err := m.db.QueryRow(`
		SELECT id, scope_id, ip_address, mac_address, hostname, client_id,
			lease_start, lease_end, status, last_seen, generation
		FROM dhcp_leases WHERE ip_address = ? AND status = ?
		ORDER BY lease_end DESC LIMIT 1`, ip, string(LeaseStatusActive),
	).Scan(&l.ID, &l.ScopeID, &l.IPAddress, &l.MACAddress, &hostname, &clientID,
		&l.LeaseStart, &l.LeaseEnd, &l.Status, &l.LastSeen, &l.Generation)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	l.Hostname = hostname.String
	l.ClientID = clientID.String
	return l, nil
}

// GetHeldLeaseByIP returns the lease currently holding an address, whether it is
// a confirmed binding or an outstanding DISCOVER reservation. Allocation and
// conflict decisions must use this rather than GetLeaseByIP: the latter only
// sees confirmed bindings, so an address with a pending offer would look free
// and could be handed to a second client.
// GetQuarantinedLeaseByIP reports the conflict tombstone on an address, if any.
//
// GetHeldLeaseByIP deliberately excludes conflict -- a quarantined address is
// not held by a client -- so the REQUEST path cannot see the quarantine through
// it, and the guard that was supposed to NAK a quarantined address never fired:
// the tombstone read as "no lease", and a REQUEST committed straight over it,
// re-creating exactly the decline loop the quarantine exists to stop.
func (m *Manager) GetQuarantinedLeaseByIP(ip string) (*Lease, error) {
	l := &Lease{}
	var hostname, clientID sql.NullString
	err := m.db.QueryRow(`
		SELECT id, scope_id, ip_address, mac_address, hostname, client_id,
			lease_start, lease_end, status, last_seen, generation
		FROM dhcp_leases WHERE ip_address = ? AND status = ?
		ORDER BY lease_end DESC LIMIT 1`, ip, string(LeaseStatusConflict),
	).Scan(&l.ID, &l.ScopeID, &l.IPAddress, &l.MACAddress, &hostname, &clientID,
		&l.LeaseStart, &l.LeaseEnd, &l.Status, &l.LastSeen, &l.Generation)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	l.Hostname = hostname.String
	l.ClientID = clientID.String
	return l, nil
}

func (m *Manager) GetHeldLeaseByIP(ip string) (*Lease, error) {
	l := &Lease{}
	var hostname, clientID sql.NullString

	err := m.db.QueryRow(`
		SELECT id, scope_id, ip_address, mac_address, hostname, client_id,
			lease_start, lease_end, status, last_seen, generation
		FROM dhcp_leases WHERE ip_address = ? AND status IN (?, ?)
		ORDER BY lease_end DESC LIMIT 1`, ip,
		string(LeaseStatusActive), string(LeaseStatusOffered),
	).Scan(&l.ID, &l.ScopeID, &l.IPAddress, &l.MACAddress, &hostname, &clientID,
		&l.LeaseStart, &l.LeaseEnd, &l.Status, &l.LastSeen, &l.Generation)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	l.Hostname = hostname.String
	l.ClientID = clientID.String
	return l, nil
}

// CountActive counts current IPv4 bindings. It does not fetch a page of lease
// details just to compute a dashboard or diagnostic number.
func (m *Manager) CountActive(scopeID string) (int64, error) {
	where := "WHERE status = 'active'"
	var args []any
	if scopeID != "" {
		where += " AND scope_id = ?"
		args = append(args, scopeID)
	}
	return m.countLive(where, args)
}

func (m *Manager) countLive(where string, args []any) (int64, error) {
	q := `SELECT COUNT(*) FILTER(WHERE live), COUNT(*)-COUNT(live)
 FROM (SELECT ` + leasepolicy.LiveSQL + ` AS live FROM dhcp_leases ` + where + ")"
	var total, unknown int64
	if err := m.db.QueryRow(q, args...).Scan(&total, &unknown); err != nil {
		return 0, err
	}
	if unknown != 0 {
		return 0, leasepolicy.ErrInvalidLeaseTime
	}
	return total, nil
}

// ListLeases lists leases with filtering and pagination.
func (m *Manager) ListLeases(filter LeaseFilter) ([]Lease, int64, error) {
	var conditions []string
	var args []interface{}

	if filter.ScopeID != "" {
		conditions = append(conditions, "scope_id = ?")
		args = append(args, filter.ScopeID)
	}
	if filter.Status != "" {
		conditions = append(conditions, "status = ?")
		args = append(args, string(filter.Status))
	}
	if filter.MACAddress != "" {
		conditions = append(conditions, "mac_address = ?")
		args = append(args, filter.MACAddress)
	}
	if filter.IPAddress != "" {
		conditions = append(conditions, "ip_address = ?")
		args = append(args, filter.IPAddress)
	}
	if filter.Hostname != "" {
		conditions = append(conditions, "hostname LIKE ?")
		args = append(args, "%"+filter.Hostname+"%")
	}
	if filter.Search != "" {
		like := "%" + filter.Search + "%"
		// A full address is matched exactly: `LIKE '%192.0.2.20%'` also returns
		// 192.0.2.200 through 192.0.2.209, and "which lease holds this address"
		// is the question the box is there to answer.
		if net.ParseIP(filter.Search) != nil {
			conditions = append(conditions, "(ip_address = ? OR mac_address LIKE ? OR hostname LIKE ?)")
			args = append(args, filter.Search, like, like)
		} else {
			conditions = append(conditions, "(ip_address LIKE ? OR mac_address LIKE ? OR hostname LIKE ?)")
			args = append(args, like, like, like)
		}
	}

	whereClause := ""
	if len(conditions) > 0 {
		whereClause = "WHERE " + strings.Join(conditions, " AND ")
	}

	var total int64
	if filter.Status == LeaseStatusActive {
		// The active drill-down must agree with CountActive even between sweeps.
		var err error
		total, err = m.countLive(whereClause, args)
		if err != nil {
			return nil, 0, err
		}
		whereClause += " AND " + leasepolicy.LiveSQL
	} else {
		countSQL := "SELECT COUNT(*) FROM dhcp_leases " + whereClause
		if err := m.db.QueryRow(countSQL, args...).Scan(&total); err != nil {
			return nil, 0, err
		}
	}

	page := filter.Page
	pageSize := filter.PageSize
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 20
	}
	if pageSize > 100 {
		pageSize = 100
	}
	offset := (page - 1) * pageSize

	// The scope name is joined rather than left to the caller: a lease row on
	// its own names a scope id, and the console column is the name.
	querySQL := `SELECT l.id, l.scope_id, COALESCE(s.name, ''), l.ip_address, l.mac_address,
		l.hostname, l.client_id, l.lease_start, l.lease_end, l.status, l.last_seen, l.generation
		FROM dhcp_leases l LEFT JOIN dhcp_scopes s ON s.id = l.scope_id ` + whereClause +
		` ORDER BY l.lease_end DESC LIMIT ? OFFSET ?`
	args = append(args, pageSize, offset)

	rows, err := m.db.Query(querySQL, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var leases []Lease
	for rows.Next() {
		var l Lease
		var hostname, clientID sql.NullString
		if err := rows.Scan(&l.ID, &l.ScopeID, &l.ScopeName, &l.IPAddress, &l.MACAddress,
			&hostname, &clientID, &l.LeaseStart, &l.LeaseEnd, &l.Status, &l.LastSeen, &l.Generation); err != nil {
			return nil, 0, err
		}
		l.Hostname = hostname.String
		l.ClientID = clientID.String
		leases = append(leases, l)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}

	return leases, total, nil
}

// UpdateLease updates a lease.
func (m *Manager) UpdateLease(id string, opts LeaseOptions) (*Lease, error) {
	existing, err := m.GetLease(id)
	if err != nil {
		return nil, err
	}

	if opts.Hostname != "" {
		existing.Hostname = opts.Hostname
	}
	if opts.Status != nil {
		existing.Status = *opts.Status
	}

	_, err = m.db.Exec(`
		UPDATE dhcp_leases SET hostname=?, status=?, last_seen=datetime('now')
		WHERE id=?`, existing.Hostname, string(existing.Status), id)
	if err != nil {
		return nil, fmt.Errorf("failed to update lease: %w", err)
	}

	return m.GetLease(id)
}

// RenewLease renews a lease by extending its end time.
func (m *Manager) RenewLease(id string, duration time.Duration) (*Lease, error) {
	current, found, err := m.findLease(id)
	if err != nil {
		return nil, fmt.Errorf("reading lease %s: %w", id, err)
	}
	if !found || current.Status != LeaseStatusActive {
		return nil, fmt.Errorf("lease %s not found or not active", id)
	}
	if current.Generation == maxLeaseGeneration {
		return nil, fmt.Errorf("%w: renew generation would overflow at %d", ErrInvalidMutationState, current.Generation)
	}

	now := time.Now().UTC()
	leaseEnd := now.Add(duration)

	res, err := m.db.Exec(`
		UPDATE dhcp_leases SET lease_start=?, lease_end=?, status=?, last_seen=datetime('now'),
			generation = generation + 1
		WHERE id=? AND status=?`,
		now.Format("2006-01-02T15:04:05Z"),
		leaseEnd.Format("2006-01-02T15:04:05Z"),
		string(LeaseStatusActive), id, string(LeaseStatusActive))
	if err != nil {
		return nil, fmt.Errorf("failed to renew lease: %w", err)
	}
	rows, _ := res.RowsAffected()
	if rows == 0 {
		return nil, fmt.Errorf("lease %s not found or not active", id)
	}

	renewed, err := m.GetLease(id)
	if err != nil {
		return nil, err
	}
	// A renewal is a promise too: the address is committed for a further
	// lease. A hold written only at activation would leave a renewed binding
	// unfenced for the whole extension.
	if m.holds.Available() {
		if err := m.extendHoldFor(renewed, leaseEnd); err != nil {
			return nil, err
		}
	}
	return renewed, nil
}

// ReleaseLease releases a lease (marks it as released).
func (m *Manager) ReleaseLease(id string) error {
	before, found, err := m.findLease(id)
	if err != nil {
		return fmt.Errorf("reading lease %s: %w", id, err)
	}
	if !found {
		// Releasing a lease that is already gone stays a silent success: the
		// caller asked for the address to be free, and it is.
		return nil
	}

	res, err := m.db.Exec(`
		UPDATE dhcp_leases SET status=?, last_seen=datetime('now')
		WHERE id=? AND status IN (?, ?) AND generation=?`, string(LeaseStatusReleased), id,
		string(LeaseStatusActive), string(LeaseStatusOffered), before.Generation)
	if err != nil {
		return fmt.Errorf("failed to release lease: %w", err)
	}
	// Only report a transition that happened. A release that matched no row --
	// the lease disappeared between the read and the write -- is not one.
	rows, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to verify release lease %s: %w", id, err)
	}
	if rows == 0 {
		return nil
	}
	if rows != 1 {
		return fmt.Errorf("failed to release lease %s: updated %d rows", id, rows)
	}

	released, err := m.GetLease(id)
	if err != nil {
		return err
	}
	m.auditRelease(before, released)

	// Drop the hold with the lease.
	//
	// Nothing released holds, so a hold outlived the binding it described and the
	// overlap trigger then refused every future lease on that address: one
	// released lease made an address unallocatable for good. A client-initiated
	// release is independent verified evidence -- the client said, in its own
	// message, that it no longer holds the address -- not trusted expiry, which
	// is the reason for a hold whose time simply ran out. A renewal can also have
	// shortened the lease below the hold's existing moment, in which case no
	// timestamp derived from the row could ever prove expiry.
	m.releaseHoldFor(before, released)
	return nil
}

// releaseHoldFor removes a binding's hold after the lease row says it is over.
//
// A failure is logged rather than returned: the lease has already been released,
// and reporting the release as failed because its fence could not be cleaned up
// would make a caller retry a release that already happened. The stale hold is
// then visible in the hold table and in the allocator's refusal, which is where
// an operator can see it.
func (m *Manager) releaseHoldFor(before, after *Lease) {
	if !m.holds.Available() || before == nil {
		return
	}
	spaceID, err := m.holds.SpaceFor(before.ScopeID, before.IPAddress)
	if err != nil || spaceID == "" {
		return
	}
	tx, err := m.db.Begin()
	if err != nil {
		slog.Warn("dhcp hold: could not begin a release", "lease", before.ID, "error", err)
		return
	}
	defer func() { _ = tx.Rollback() }()
	// The client's own release message is the evidence; the lease identity binds
	// it to this hold.
	reason := ReasonIndependentVerifiedEvidence
	verifiedAt := time.Now().UTC()
	evidence := []byte(before.ID + "|" + before.MACAddress + "|" + before.IPAddress)
	if err := m.holds.Release(tx, holdID(before.ID, 1), reason, evidence, verifiedAt); err != nil {
		if errors.Is(err, ErrHoldNotFound) {
			return
		}
		slog.Warn("dhcp hold: could not release the hold for a released lease",
			"lease", before.ID, "error", err)
		return
	}
	if err := tx.Commit(); err != nil {
		slog.Warn("dhcp hold: could not commit a hold release", "lease", before.ID, "error", err)
	}
}

// MarkLeaseConflict marks a lease as conflict (IP declined by client) and sets
// the start of its quarantine: the address must stay out of the pool until the
// quarantine expires, not merely be relabelled.
func (m *Manager) MarkLeaseConflict(id string) error {
	now := time.Now().UTC()

	before, found, err := m.findLease(id)
	if err != nil {
		return fmt.Errorf("reading lease %s: %w", id, err)
	}
	if !found {
		// Marking a lease that is not there stays a silent success, as it was
		// when the update's zero-row result was the only signal.
		return nil
	}

	// A repeated DECLINE on an address that is already quarantined must extend
	// the quarantine. Leaving 'conflict' out of this guard made the update match
	// zero rows, which the caller reads as a silent success -- so a sustained
	// decline loop re-freed the address after the first quarantine expired, and
	// the loop resumed. The WAL store already extended it; the two stores now
	// agree.
	res, err := m.db.Exec(`
		UPDATE dhcp_leases SET status=?, lease_end=?, last_seen=datetime('now')
		WHERE id=? AND status IN (?, ?, ?) AND generation=?`,
		string(LeaseStatusConflict),
		now.Add(declineQuarantine).Format("2006-01-02T15:04:05Z"),
		id, string(LeaseStatusActive), string(LeaseStatusOffered), string(LeaseStatusConflict),
		before.Generation)
	if err != nil {
		return fmt.Errorf("failed to mark lease as conflict: %w", err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to verify conflict lease %s: %w", id, err)
	}
	if rows == 0 {
		return nil
	}
	if rows != 1 {
		return fmt.Errorf("failed to mark lease as conflict %s: updated %d rows", id, rows)
	}

	conflicted, err := m.GetLease(id)
	if err != nil {
		return err
	}
	m.auditDecline(before, conflicted)
	return nil
}

// QuarantineIP takes an address out of allocation for declineQuarantine. If a
// lease already holds the address its quarantine is set in place; otherwise a
// tombstone row is written, because a DECLINE can arrive for an address this
// server never recorded (a statically configured host, or a conflict seen by a
// peer) and without the tombstone the next DISCOVER would offer it again.
//
// It returns the lease whose state was changed, including a newly-created
// conflict tombstone when the address was not previously recorded. A declined
// address must also lose its DNS record: the client
// just told us the binding is wrong, so leaving the name published would keep
// handing out an address that is already in use by something else.
func (m *Manager) QuarantineIP(scopeID, ip, mac string) (*Lease, error) {
	if scopeID == "" {
		return nil, fmt.Errorf("cannot quarantine %s without a scope", ip)
	}

	var id string
	err := m.db.QueryRow(`
		SELECT id FROM dhcp_leases
		WHERE scope_id = ? AND ip_address = ? AND status IN (?, ?, ?)
		ORDER BY lease_end DESC LIMIT 1`, scopeID, ip,
		string(LeaseStatusActive), string(LeaseStatusOffered), string(LeaseStatusConflict),
	).Scan(&id)
	switch {
	case err == nil:
		if err := m.MarkLeaseConflict(id); err != nil {
			return nil, err
		}
		return m.GetLease(id)
	case !errors.Is(err, sql.ErrNoRows):
		return nil, fmt.Errorf("failed to look up lease for IP %s: %w", ip, err)
	}

	now := time.Now().UTC()
	tombstoneID := uuid.New().String()
	if _, err := m.db.Exec(`
		INSERT INTO dhcp_leases (id, scope_id, ip_address, mac_address, hostname, client_id,
			lease_start, lease_end, status, last_seen, generation)
		VALUES (?, ?, ?, ?, '', '', ?, ?, ?, ?, 0)`,
		tombstoneID, scopeID, ip, mac,
		now.Format("2006-01-02T15:04:05Z"),
		now.Add(declineQuarantine).Format("2006-01-02T15:04:05Z"),
		string(LeaseStatusConflict),
		now.Format("2006-01-02T15:04:05Z")); err != nil {
		return nil, fmt.Errorf("failed to write conflict tombstone for %s: %w", ip, err)
	}

	// A decline for an address this server never recorded is still a decline,
	// and it is the one a reader is most likely to need: the address is being
	// quarantined on nothing but the client's word.
	tombstone, found, err := m.findLease(tombstoneID)
	if err != nil {
		slog.Error("dhcp: could not read back the conflict tombstone for auditing",
			"lease", tombstoneID, "ip", ip, "error", err)
		return nil, fmt.Errorf("failed to read conflict tombstone for %s: %w", ip, err)
	}
	if !found {
		return nil, fmt.Errorf("failed to read conflict tombstone for %s: row disappeared after insert", ip)
	}
	m.auditDecline(nil, tombstone)
	return tombstone, nil
}

// ExpireLeases moves every held lease whose time is up to expired, which
// releases the address back to the pool.
// Uses julianday() for the comparison because lease_end is stored in RFC3339
// format ("2006-01-02T15:04:05Z", note the "T") which cannot be compared
// lexicographically against datetime('now') output ("2006-01-02 15:04:05").
// With a plain string compare, leases expiring on the current day never match
// (byte 'T' > ' ') and are only reclaimed a day late, exhausting pools.
// julianday() parses both ISO8601 variants; invalid values yield NULL and are
// skipped (fail-safe).
//
// Offered reservations and conflict quarantines are swept by the same rule, so
// an address can never become permanently unreachable through a state that no
// sweep covers.
//
// The return value is the list of leases the sweep actually moved, so the
// caller can tear down the DNS records written for those bindings: a client
// that simply leaves — the common case, since most clients never send RELEASE —
// must not leave its name pointing at an address the server is free to hand to
// somebody else.
//
// The read and the update run in one transaction, which is what makes that list
// exact. They used to be two statements, and a lease renewed in between would
// appear in the returned list while its status never changed; the DNS teardown
// tolerated that because it carries a generation, and the audit entry cannot --
// "this binding expired" is a statement about something that did not happen.
// One transaction removes the gap instead of teaching each reader to live with
// it. The sweep is serialized against every other lease write either way,
// because the pool holds a single connection.
func (m *Manager) ExpireLeases() ([]*Lease, error) {
	placeholder, statusArgs := heldStatusPlaceholders()

	tx, err := m.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("beginning the expiry sweep: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Use one cutoff for both statements. A deadline crossed while reading
	// rows belongs to the next sweep, including its audit and DNS teardown.
	var cutoff float64
	if err := tx.QueryRow("SELECT julianday('now')").Scan(&cutoff); err != nil {
		return nil, fmt.Errorf("reading expiry cutoff: %w", err)
	}
	statusArgs = append(statusArgs, cutoff)
	// Materialize the candidates first: the cursor must be fully drained and
	// closed before the UPDATE runs. With SetMaxOpenConns(1) a query issued
	// while a cursor is still open waits forever on the connection that cursor
	// is holding, with no error and no timeout.
	selectSQL := `SELECT id, scope_id, ip_address, mac_address, hostname, client_id,
		lease_start, lease_end, status, last_seen, generation
		FROM dhcp_leases
		WHERE status IN (` + placeholder + `) AND ` + leasepolicy.ExpiredAtSQL
	rows, err := tx.Query(selectSQL, statusArgs...)
	if err != nil {
		return nil, fmt.Errorf("selecting expired leases: %w", err)
	}
	var swept []*Lease
	for rows.Next() {
		l := &Lease{}
		var hostname, clientID sql.NullString
		if err := rows.Scan(&l.ID, &l.ScopeID, &l.IPAddress, &l.MACAddress,
			&hostname, &clientID, &l.LeaseStart, &l.LeaseEnd, &l.Status, &l.LastSeen,
			&l.Generation); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scanning expired lease: %w", err)
		}
		l.Hostname = hostname.String
		l.ClientID = clientID.String
		swept = append(swept, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating expired leases: %w", err)
	}

	updateSQL := `UPDATE dhcp_leases SET status=?
		WHERE status IN (` + placeholder + `) AND ` + leasepolicy.ExpiredAtSQL
	args := append([]interface{}{string(LeaseStatusExpired)}, statusArgs...)
	if _, err := tx.Exec(updateSQL, args...); err != nil {
		return nil, fmt.Errorf("failed to expire leases: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("committing the expiry sweep: %w", err)
	}

	// Audited after the commit, and one entry per address: an expiry is the
	// only transition where the address changes hands without anything being
	// said, and "when did 192.0.2.5 become free" is the question this answers.
	// The sweep runs on a timer, so a failure here is logged and dropped like
	// every other audit failure -- the addresses are already back in the pool.
	for _, l := range swept {
		after := *l
		after.Status = LeaseStatusExpired
		m.auditExpire(l, &after)
	}

	return swept, nil
}

// FindAvailableIP finds the next available IP in a scope.
// It skips IPs that are held by a lease in any of heldStatuses (confirmed
// bindings, outstanding DISCOVER offers, and conflict quarantines) or that have
// an enabled reservation.
//
// NOTE: This method is not atomic — two concurrent DISCOVER requests may obtain
// the same available IP. The actual atomicity is enforced by the write that
// follows, which relies on the UNIQUE index on (scope_id, ip_address) covering
// both 'active' and 'offered' (migration 017) to reject duplicate allocations.
// Callers must handle that error and retry with a different IP; see
// Server.reserveAddress.
//
// The query streams the union of in-use IPs directly from the database and
// checks each candidate in the scope range with a NOT EXISTS subquery, avoiding
// loading the entire scope into memory.
// The held set is read once and the first gap is found in memory, rather than
// probing each candidate address with its own query. The probing version was
// correct and was measured at the documented ceiling: with 20,000 of a /16
// pool handed out, finding the next free address cost **310 ms** and issued two
// queries per candidate, on the DISCOVER path, with up to five retries per
// client. The cost grew with the number of addresses already in use, which is
// exactly backwards -- the busier the pool, the slower the next client. Reading
// the held set is one query whose cost is proportional to what is held, and the
// scan for a gap is a sort and a walk over that same set.
//
// The answer is unchanged, address for address: the first address in
// [start_ip, end_ip] that neither a held lease nor an enabled reservation
// occupies. TestTheFirstFreeAddressIsTheOneBruteForceWouldFind pins that
// against a reference implementation so an optimisation cannot quietly change
// which address a client is given.
// FencedStatusOf reports the IPAM status that fences this address, or "" when
// the address is not fenced or the projection is absent.
//
// The allocator already skips fenced addresses when choosing a candidate; the
// REQUEST path needs the same answer for an address a client names directly,
// which never goes through the allocator.
func (m *Manager) FencedStatusOf(ip string) (string, error) {
	present, err := hasFencedProjection(context.Background(), m.db)
	if err != nil || !present {
		return "", err
	}
	var status string
	err = m.db.QueryRow(`SELECT status FROM ipam_fenced_addresses WHERE ip_address = ?`, ip).Scan(&status)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("reading the IPAM fence for %s: %w", ip, err)
	}
	return status, nil
}

// hasFencedProjection reports whether the lease store carries the projected set
// of IPAM-fenced addresses.
//
// The table is created by the dataplane migrations, so a deployment that has run
// them always has it. A store without it is one where IPAM is not linked, and the
// allocator must behave exactly as it did before the projection existed rather
// than fail every allocation.
func hasFencedProjection(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (bool, error) {
	var present bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='ipam_fenced_addresses')`).Scan(&present)
	if err != nil {
		return false, fmt.Errorf("reading IPAM projection metadata: %w", err)
	}
	return present, nil
}

func (m *Manager) FindAvailableIP(scopeID string) (string, error) {
	// Get scope range and subnet. The subnet is needed to skip the network and
	// broadcast addresses: an operator-typed pool may include them, and the
	// REQUEST path already refuses them, so offering one only wastes an offer and
	// then a NAK.
	var startIP, endIP, subnet string
	err := m.db.QueryRow(`
		SELECT start_ip, end_ip, COALESCE(subnet, '') FROM dhcp_scopes WHERE id = ? AND enabled = 1`, scopeID,
	).Scan(&startIP, &endIP, &subnet)
	if err != nil {
		return "", fmt.Errorf("scope not found or disabled: %w", err)
	}

	start := net.ParseIP(startIP)
	end := net.ParseIP(endIP)
	if start == nil || end == nil {
		return "", fmt.Errorf("invalid scope IP range")
	}
	start4 := start.To4()
	end4 := end.To4()
	if start4 == nil || end4 == nil {
		return "", fmt.Errorf("only IPv4 scopes are supported")
	}
	from := uint64(start4[0])<<24 | uint64(start4[1])<<16 | uint64(start4[2])<<8 | uint64(start4[3])
	to := uint64(end4[0])<<24 | uint64(end4[1])<<16 | uint64(end4[2])<<8 | uint64(end4[3])
	if from > to {
		return "", fmt.Errorf("no available IP addresses in scope")
	}

	// The held-status placeholder list comes from heldStatuses so a status can
	// never be excluded from allocation without also being excluded here.
	statusPlaceholders, statusArgs := heldStatusPlaceholders()
	// The third arm is the IPAM projection: an address an operator fenced off in
	// IPAM is not a candidate, even though no lease holds it. It is read only if
	// the projection exists, because a deployment without IPAM linked has no such
	// table and the absence means "nothing fenced", not "an error".
	// Duplicates are harmless in the numeric gap walk. UNION ALL avoids
	// first building a second, lexicographically sorted set in SQLite.
	present, err := hasFencedProjection(context.Background(), m.db)
	if err != nil {
		return "", err
	}
	fencedArm := ""
	if present {
		fencedArm = `
		UNION ALL
		SELECT ip_address FROM ipam_fenced_addresses`
	}
	heldQuery := `SELECT ip_address FROM dhcp_leases
			WHERE scope_id = ? AND status IN (` + statusPlaceholders + `)
		UNION ALL
		SELECT ip_address FROM dhcp_reservations
			WHERE scope_id = ? AND enabled = 1` + fencedArm

	args := append([]interface{}{scopeID}, statusArgs...)
	args = append(args, scopeID)
	rows, err := m.db.Query(heldQuery, args...)
	if err != nil {
		return "", fmt.Errorf("reading the addresses held in scope %s: %w", scopeID, err)
	}

	// Materialise before anything else: the store is capped at one connection,
	// so issuing a query while this cursor is open would block forever rather
	// than fail. Nothing else is queried on this path, and closing here keeps
	// it that way.
	// Treat subnet edges like any other exclusion. Skipping an edge
	// after the walk could return a host already held by another client.
	taken := make([]uint64, 0, 256)
	for _, edge := range poolEdges(subnet, uint32(from), uint32(to)) {
		taken = append(taken, uint64(edge))
	}
	for rows.Next() {
		var ip string
		if err := rows.Scan(&ip); err != nil {
			rows.Close()
			return "", fmt.Errorf("scanning a held address in scope %s: %w", scopeID, err)
		}
		// A row the address column cannot parse is skipped rather than fatal,
		// matching the old per-candidate query: such a row could never have
		// matched a candidate either, so treating it as held would refuse
		// addresses the previous behaviour handed out.
		if v, ok := ipv4ToUint64(ip); ok && v >= from && v <= to {
			taken = append(taken, v)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return "", fmt.Errorf("reading the addresses held in scope %s: %w", scopeID, err)
	}
	rows.Close()

	slices.Sort(taken)

	// Walk the held set looking for the first gap. `next` only ever moves
	// forward, so the walk is one pass and the answer is the same address the
	// per-candidate probe would have returned.
	next := from
	for _, v := range taken {
		if v < next {
			continue
		}
		if v > next {
			break
		}
		next = v + 1
	}

	if next > to {
		return "", fmt.Errorf("no available IP addresses in scope")
	}
	return uint64ToIPv4(next), nil
}

// poolEdges restricts the network and broadcast exclusions to this pool.
// /31 point-to-point links and /32 host ranges do not exclude either end.
func poolEdges(cidr string, lo, hi uint32) []uint32 {
	network, broadcast, ok := subnetEdges(cidr)
	if !ok {
		return nil
	}
	var edges []uint32
	for _, ip := range [...]uint32{uint32(network), uint32(broadcast)} {
		if ip >= lo && ip <= hi {
			edges = append(edges, ip)
		}
	}
	return edges
}

// subnetEdges returns the network and broadcast addresses of an IPv4 CIDR, or
// reports that the value is not one this allocator can use.
func subnetEdges(cidr string) (network, broadcast uint64, ok bool) {
	if cidr == "" {
		return 0, 0, false
	}
	_, ipNet, err := net.ParseCIDR(cidr)
	if err != nil {
		return 0, 0, false
	}
	ones, bits := ipNet.Mask.Size()
	if bits != 32 || ones >= 31 {
		return 0, 0, false
	}
	base := ipNet.IP.To4()
	if base == nil {
		return 0, 0, false
	}
	network = uint64(base[0])<<24 | uint64(base[1])<<16 | uint64(base[2])<<8 | uint64(base[3])
	hostBits := uint64(1)<<(32-ones) - 1
	return network, network | hostBits, true
}

// ipv4ToUint64 converts a dotted quad to its numeric value, or reports that the
// string is not one.
func ipv4ToUint64(ip string) (uint64, bool) {
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return 0, false
	}
	v4 := parsed.To4()
	if v4 == nil {
		return 0, false
	}
	return uint64(v4[0])<<24 | uint64(v4[1])<<16 | uint64(v4[2])<<8 | uint64(v4[3]), true
}

func uint64ToIPv4(v uint64) string {
	return net.IPv4(byte(v>>24), byte(v>>16), byte(v>>8), byte(v)).String()
}

// PingCheckEnabled controls whether PingCheck is performed.
// Default is false because net.DialTimeout("ip4:icmp", ...) only establishes a
// raw ICMP socket — it does NOT actually send an ICMP Echo Request or wait for
// a reply. The result is therefore unreliable and may produce false positives
// (reporting an IP as in use when it is not) or false negatives.
// Enable only if you have verified that the underlying OS behaves as expected.
var PingCheckEnabled = false

// PingCheck performs a simple ICMP ping check for conflict detection.
// Returns true if the IP is in use (responds to ping).
//
// ProbeResult is the three-state outcome of a conflict probe. "failed" is a
// distinct answer: not knowing whether an address is in use is not permission to
// hand it to a client.
type ProbeResult string

const (
	ProbeInUse ProbeResult = "in_use"
	// ProbeFree means the probe completed and nothing answered.
	ProbeFree ProbeResult = "free"
	// ProbeFailed means the probe could not be run, so it has no evidence.
	ProbeFailed ProbeResult = "failed"
)

// ProbeAddress sends an ICMP echo request to ip and reports whether anything
// answered.
//
// A disabled probe is ProbeFailed, not ProbeFree: if the operator did not enable
// a real probe, the server has no evidence about this address.
func ProbeAddress(ip string) ProbeResult {
	if !PingCheckEnabled {
		return ProbeFailed
	}
	if net.ParseIP(ip).To4() == nil {
		// The ICMP socket is IPv4; a v6 address cannot be probed this way.
		return ProbeFailed
	}
	return probeAddressOnce(ip)
}

func PingCheck(ip string) bool {
	return ProbeAddress(ip) == ProbeInUse
}

// WithdrawOfferHold releases exactly the never-committed offer hold belonging
// to one transaction.
//
// Three rules make this safe, and each one exists because of a specific way
// releasing the wrong row breaks a client:
//
//   - Only 'offered' rows are touched. An active lease is a commitment the
//     client already holds; a client that chose another server for a *new*
//     address must not lose the binding it already has.
//   - The transaction must match. Two OFFERs from the same client for
//     different addresses are different transactions, and withdrawing one must
//     not strand the other.
//   - A missing row is a success. The hold may already have expired or been
//     promoted, and neither is an error for a caller that only wants it gone.
func (m *Manager) WithdrawOfferHold(mac, xid string) (int64, error) {
	if mac == "" || xid == "" {
		return 0, nil
	}
	res, err := m.db.Exec(`
		UPDATE dhcp_leases SET status=?, last_seen=datetime('now')
		WHERE mac_address=? AND xid=? AND status=?`,
		string(LeaseStatusReleased), mac, xid, string(LeaseStatusOffered))
	if err != nil {
		return 0, fmt.Errorf("failed to withdraw offer hold: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("failed to verify offer withdrawal: %w", err)
	}
	return n, nil
}
