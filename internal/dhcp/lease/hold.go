package lease

import (
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"time"
)

// Errors returned by the hold model.
var (
	// ErrHoldNotFound means no hold exists for the binding.
	ErrHoldNotFound = errors.New("resource hold not found")
	// ErrHoldReleaseUnproven means the evidence offered cannot release the
	// hold. The DDL enforces the same rule; this exists so a caller can report
	// the reason instead of a bare constraint failure.
	ErrHoldReleaseUnproven = errors.New("hold release is unproven")
)

// Hold is a range of address space promised to one binding.
//
// A lease row says what the server committed. A hold says what the server may
// not give away, and it survives the row: releasing one needs evidence, not an
// absence of the row. The two tables are deliberately different things.
type Hold struct {
	HoldID      string
	SpaceID     string
	Family      int
	Lo, Hi      []byte
	BindingID   string
	SafeReuseMs *int64
	Revision    int64
}

// HoldStore writes and releases v4 address holds.
type HoldStore struct {
	db *sql.DB
	// available is false when resource_hold has not been created by the
	// migrations on this database.
	available bool
}

func NewHoldStore(db *sql.DB) *HoldStore {
	s := &HoldStore{db: db}
	if db == nil {
		return s
	}
	// A database whose migrations have not created resource_hold yet has no
	// hold model. That must not stop DHCP from serving: the address is still
	// fenced by the lease row itself, and a missing fence is a weaker promise
	// rather than an outage. The store therefore reports itself unavailable
	// instead of failing every activation.
	s.available = s.tableExists()
	return s
}

func (s *HoldStore) tableExists() bool {
	return tableExistsIn(s.db)
}

// holdQuerier is satisfied by both *sql.DB and *sql.Tx.
type holdQuerier interface {
	QueryRow(query string, args ...any) *sql.Row
}

// tableExistsIn answers the question on any handle. A caller already inside a
// transaction must pass its own handle: on a single-connection SQLite store a
// query through the pool waits forever for the connection the transaction
// holds, with no error and no timeout.
func tableExistsIn(q holdQuerier) bool {
	var name string
	err := q.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name='resource_hold'`).Scan(&name)
	return err == nil && name == "resource_hold"
}

// Available reports whether the hold tables exist in this database.
//
// The check is made per call rather than once at construction: a store built
// before the migrations ran, or against a database that was replaced underneath
// it, would otherwise report itself permanently unavailable and silently stop
// fencing addresses.
func (s *HoldStore) Available() bool {
	if s == nil || s.db == nil {
		return false
	}
	return s.tableExists()
}

// AvailableTx is the transaction-safe form.
func (s *HoldStore) AvailableTx(tx *sql.Tx) bool {
	if s == nil || tx == nil {
		return false
	}
	return tableExistsIn(tx)
}

// SpaceFor resolves the network space an address belongs to. An address with no
// projection yields "", which the caller treats as "nothing to fence".
func (s *HoldStore) SpaceFor(scopeID, ip string) (string, error) {
	var spaceID sql.NullString
	err := s.db.QueryRow(`
		SELECT s.space_id FROM dhcp_scopes d
		LEFT JOIN ipam_subnets s ON s.cidr = d.subnet
		WHERE d.id = ?`, scopeID).Scan(&spaceID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return spaceID.String, nil
}

// holdID derives a stable id from the binding and revision. A hold that is
// extended keeps its id and advances its revision; a new binding gets a new id.
func holdID(bindingID string, revision int64) string {
	return fmt.Sprintf("hold-%s-%d", bindingID, revision)
}

// ipv4Range encodes an address as the four bytes the schema's CHECK requires
// for family 4. A v6-mapped form would be sixteen bytes and fail the length
// constraint, so the conversion is explicit rather than left to net.IP.
func holdRangeBytes(ip net.IP) ([]byte, []byte, error) {
	v4 := ip.To4()
	if v4 == nil {
		return nil, nil, fmt.Errorf("hold: %s is not IPv4", ip)
	}
	b := make([]byte, 4)
	copy(b, v4)
	return b, b, nil
}

// Acquire writes the hold for a committed binding. It must be called inside
// the same transaction as the lease write: a hold that exists without its
// binding would fence off an address nobody owns, and a binding without its
// hold could be handed to a second client while the first still believes it
// holds the address.
func (s *HoldStore) Acquire(tx *sql.Tx, spaceID, bindingID string, ip net.IP, safeReuse time.Time) (*Hold, error) {
	if !s.available {
		return nil, nil
	}
	lo, hi, err := holdRangeBytes(ip)
	if err != nil {
		return nil, err
	}
	if spaceID == "" || bindingID == "" {
		return nil, fmt.Errorf("hold: space and binding are required")
	}
	// The promise is stored at whole-second precision, matching the lease row
	// it is derived from. A sub-second component would make the stored moment
	// strictly later than the lease's own end, and a release that proves itself
	// from the row -- truncated to seconds by the column format -- could then
	// never satisfy it: the hold would survive the release and the overlap
	// trigger would keep the address fenced for ever.
	reuseMs := safeReuse.UTC().Truncate(time.Second).UnixMilli()
	h := &Hold{
		HoldID: holdID(bindingID, 1), SpaceID: spaceID, Family: 4,
		Lo: lo, Hi: hi, BindingID: bindingID, SafeReuseMs: &reuseMs, Revision: 1,
	}
	if _, err := tx.Exec(`
		INSERT INTO resource_hold (hold_id, space_id, family, lo, hi, binding_id, safe_reuse_ms, revision)
		VALUES (?, ?, 4, ?, ?, ?, ?, 1)`,
		h.HoldID, h.SpaceID, h.Lo, h.Hi, h.BindingID, reuseMs); err != nil {
		return nil, fmt.Errorf("hold: acquiring %s for %s: %w", ip, bindingID, err)
	}
	return h, nil
}

// Extend pushes an existing hold's safe-reuse moment later, revision+1.
//
// A renewal must not INSERT: the row for this binding already exists, so the
// primary key and the overlap trigger both abort, and every renewal in a
// deployment with an IPAM projection would fail with no acknowledgement at all.
// The update trigger explicitly supports revision+1, and it refuses to shorten
// the promise, so passing an earlier moment is a no-op the caller can ignore.
func (s *HoldStore) Extend(tx *sql.Tx, bindingID string, safeReuse time.Time) error {
	if !s.available {
		return nil
	}
	if bindingID == "" {
		return fmt.Errorf("hold: binding is required")
	}
	// The promise is stored at whole-second precision, matching the lease row
	// it is derived from. A sub-second component would make the stored moment
	// strictly later than the lease's own end, and a release that proves itself
	// from the row -- truncated to seconds by the column format -- could then
	// never satisfy it: the hold would survive the release and the overlap
	// trigger would keep the address fenced for ever.
	reuseMs := safeReuse.UTC().Truncate(time.Second).UnixMilli()
	res, err := tx.Exec(`
		UPDATE resource_hold
		   SET safe_reuse_ms = MAX(COALESCE(safe_reuse_ms, 0), ?),
		       revision = revision + 1
		 WHERE hold_id = ?`, reuseMs, holdID(bindingID, 1))
	if err != nil {
		return fmt.Errorf("hold: extending %s: %w", bindingID, err)
	}
	// No row is not an error: a binding whose scope has no IPAM projection has
	// no hold, and a renewal of it is still valid.
	_, _ = res.RowsAffected()
	return nil
}

// Lookup returns the hold for a binding, or nil when none was ever written.
func (s *HoldStore) Lookup(bindingID string) (*Hold, error) {
	h := &Hold{}
	var lo, hi []byte
	var reuse sql.NullInt64
	err := s.db.QueryRow(`
		SELECT hold_id, space_id, family, lo, hi, binding_id, safe_reuse_ms, revision
		FROM resource_hold WHERE binding_id = ?`, bindingID).
		Scan(&h.HoldID, &h.SpaceID, &h.Family, &lo, &hi, &h.BindingID, &reuse, &h.Revision)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	h.Lo, h.Hi = lo, hi
	if reuse.Valid {
		v := reuse.Int64
		h.SafeReuseMs = &v
	}
	return h, nil
}

// ReleaseReasons are the only two the schema accepts.
const (
	ReasonTrustedExpiry               = "trusted_expiry"
	ReasonIndependentVerifiedEvidence = "independent_verified_evidence"
)

// Release removes a hold, recording the evidence that justified it.
//
// The DDL refuses an unproven release, and this method refuses it first so the
// caller learns why: a hold may only be given up once the safe-reuse time has
// passed, or on independent evidence that the address is free.
func (s *HoldStore) Release(tx *sql.Tx, holdID string, reason string, evidence []byte, verifiedAt time.Time) error {
	h := &Hold{}
	var reuse sql.NullInt64
	err := tx.QueryRow(`SELECT hold_id, revision, safe_reuse_ms FROM resource_hold WHERE hold_id = ?`, holdID).
		Scan(&h.HoldID, &h.Revision, &reuse)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: %s", ErrHoldNotFound, holdID)
	}
	if err != nil {
		return err
	}
	verifiedMs := verifiedAt.UTC().UnixMilli()
	if reason == ReasonTrustedExpiry {
		if !reuse.Valid || verifiedMs < reuse.Int64 {
			return fmt.Errorf("%w: %s is only safe to reuse after %d, verified at %d",
				ErrHoldReleaseUnproven, holdID, reuse.Int64, verifiedMs)
		}
	} else if reason != ReasonIndependentVerifiedEvidence {
		return fmt.Errorf("%w: unknown reason %q", ErrHoldReleaseUnproven, reason)
	}
	sum := sha256.Sum256(evidence)
	if _, err := tx.Exec(`
		INSERT INTO hold_release_audit (hold_id, revision, reason, evidence_hash, verified_at_ms)
		VALUES (?, ?, ?, ?, ?)`,
		holdID, h.Revision, reason, sum[:], verifiedMs); err != nil {
		return fmt.Errorf("%w: %s: %v", ErrHoldReleaseUnproven, holdID, err)
	}
	if _, err := tx.Exec(`DELETE FROM resource_hold WHERE hold_id = ?`, holdID); err != nil {
		return fmt.Errorf("hold: deleting %s: %w", holdID, err)
	}
	return nil
}

// LeaseEndTime parses a lease's stored end. It is the safe-reuse moment for a
// renewal: the address may not go to anybody else until then.
func (l *Lease) LeaseEndTime() time.Time {
	end, err := time.Parse("2006-01-02T15:04:05Z", l.LeaseEnd)
	if err != nil {
		// An unreadable end is not a reason to fence the address for no time
		// at all; fall back to a conservative hour from now.
		return time.Now().UTC().Add(time.Hour)
	}
	return end.UTC()
}

// Overlaps reports whether an address intersects any live v4 hold in the space.
// The allocator consults this so a held address is never offered again while a
// promise about it is still standing.
func (s *HoldStore) Overlaps(spaceID string, ip net.IP) (bool, error) {
	v4 := ip.To4()
	if v4 == nil {
		return false, fmt.Errorf("hold: %s is not IPv4", ip)
	}
	key := binary.BigEndian.Uint32(v4)
	rows, err := s.db.Query(`SELECT lo, hi FROM resource_hold WHERE space_id = ? AND family = 4`, spaceID)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var lo, hi []byte
		if err := rows.Scan(&lo, &hi); err != nil {
			return false, err
		}
		if len(lo) != 4 || len(hi) != 4 {
			continue
		}
		if key >= binary.BigEndian.Uint32(lo) && key <= binary.BigEndian.Uint32(hi) {
			return true, nil
		}
	}
	return false, rows.Err()
}
