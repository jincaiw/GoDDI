package lease

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jincaiw/GoDDI/internal/facts"
)

// FactsMutationWriter is an explicit, migration-stage transaction seam for
// lease mutations that publish the unified DHCP-DNS-IPAM fact envelope.
//
// Manager methods remain available to legacy and unmapped paths. The active
// DHCP owner installs this writer for mapped production lease mutations.
// Callers provide the event identity and IPAM space ID; the authoritative
// lease update, sequence allocation, envelope construction, and durable
// outbox insert are committed together.

type FactsMutationWriter struct {
	manager    *Manager
	allocator  *facts.SequenceAllocator
	outbox     *facts.ObservationOutbox
	postCommit func()
}

func NewFactsMutationWriter(manager *Manager, allocator *facts.SequenceAllocator, outbox *facts.ObservationOutbox) (*FactsMutationWriter, error) {
	if manager == nil || manager.db == nil {
		return nil, errors.New("lease facts mutation: nil manager")
	}
	if allocator == nil {
		return nil, errors.New("lease facts mutation: nil sequence allocator")
	}
	// The writer mutates through this manager, so the manager has to carry the
	// hold store too. A writer built on a manager without one would confirm
	// bindings that are never fenced -- which is the exact gap the hold model
	// exists to close.
	if manager.holds == nil {
		manager.SetHoldStore(NewHoldStore(manager.db))
	}
	if outbox == nil || outbox.Database() == nil {
		return nil, errors.New("lease facts mutation: nil observation outbox")
	}
	if allocator.Database() != manager.db {
		return nil, errors.New("lease facts mutation: sequence allocator and lease manager must share a database")
	}
	if outbox.Database() != manager.db {
		return nil, errors.New("lease facts mutation: observation outbox and lease manager must share a database")
	}
	return &FactsMutationWriter{manager: manager, allocator: allocator, outbox: outbox}, nil
}

// WithPostCommitWake installs an optional non-blocking notification invoked
// only after a mutation transaction commits successfully. The callback
// must not perform the mutation itself or assume a transaction is still open.
func (w *FactsMutationWriter) WithPostCommitWake(wake func()) *FactsMutationWriter {
	if w != nil {
		w.postCommit = wake
	}
	return w
}

func (w *FactsMutationWriter) notifyPostCommit() {
	if w != nil && w.postCommit != nil {
		w.postCommit()
	}
}

// CurrentSequence reports the durable facts high water after a mutation. HA
// request handling uses it to wait for the mirror's facts watermark as well
// as its lease watermark before returning an ACK.
func (w *FactsMutationWriter) CurrentSequence(ctx context.Context) (int64, error) {
	if w == nil || w.allocator == nil {
		return 0, errors.New("lease facts mutation: writer is unavailable")
	}
	return w.allocator.CurrentOrZero(ctx)
}

type bindingClientKey struct{}

// WithBindingClient carries the request's normalized option 61 through the
// existing lease transaction. Do not attach the identifier to IPAM facts.
func WithBindingClient(ctx context.Context, clientID string) context.Context {
	return context.WithValue(ctx, bindingClientKey{}, clientID)
}
func bindingClient(ctx context.Context) string {
	id, _ := ctx.Value(bindingClientKey{}).(string)
	return id
}

// BindLease creates a confirmed binding directly and commits its fact in the
// same transaction. This covers valid REQUEST paths that arrive without a
// matching local OFFER (for example INIT-REBOOT after a server restart).
func (w *FactsMutationWriter) BindLease(ctx context.Context, eventID, source, spaceID, scopeID, ip, mac, hostname string, duration time.Duration) (*Lease, error) {
	if err := validateFactIdentity(eventID, source, spaceID); err != nil {
		return nil, err
	}
	if strings.TrimSpace(scopeID) == "" || strings.TrimSpace(ip) == "" || strings.TrimSpace(mac) == "" {
		return nil, errors.New("lease facts mutation: scope, IP, and MAC are required")
	}
	tx, err := w.manager.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("lease facts mutation: begin bind: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().UTC()
	id := uuid.New().String()
	if _, err := tx.ExecContext(ctx, `INSERT INTO dhcp_leases
		(id, scope_id, ip_address, mac_address, hostname, client_id, lease_start, lease_end, status, last_seen, generation)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1)`, id, scopeID, ip, mac, hostname, bindingClient(ctx),
		now.Format("2006-01-02T15:04:05Z"), now.Add(duration).Format("2006-01-02T15:04:05Z"),
		string(LeaseStatusActive), now.Format("2006-01-02T15:04:05Z")); err != nil {
		return nil, fmt.Errorf("lease facts mutation: insert bind: %w", err)
	}
	after, found, err := w.manager.findLeaseTx(ctx, tx, id)
	if err != nil || !found {
		if err == nil {
			err = errors.New("lease disappeared after bind")
		}
		return nil, fmt.Errorf("lease facts mutation: read bound lease: %w", err)
	}
	if err := w.enqueueMutationFact(ctx, tx, MutationCommand{Kind: MutationBind, After: after}, eventID, source, spaceID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("lease facts mutation: commit bind: %w", err)
	}
	w.manager.auditBind(nil, after)
	w.notifyPostCommit()
	return after, nil
}

// ActivateLease performs the offered -> active transition and commits its fact
// in one transaction. It is opt-in and intentionally does not alter
// Manager.ActivateLease or the default DHCP request path.
func (w *FactsMutationWriter) ActivateLease(ctx context.Context, eventID, source, spaceID, id string, duration time.Duration) (*Lease, error) {
	if err := validateFactIdentity(eventID, source, spaceID); err != nil {
		return nil, err
	}
	tx, err := w.manager.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("lease facts mutation: begin activate: %w", err)
	}
	before, after, err := w.ActivateLeaseTx(ctx, tx, eventID, source, spaceID, id, duration)
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("lease facts mutation: commit activate: %w", err)
	}
	w.manager.auditBind(before, after)
	w.notifyPostCommit()
	return after, nil
}

// ActivateLeaseTx performs the same transition without committing. The caller
// owns commit/rollback, allowing the authoritative mutation to share a larger
// transaction boundary when the remaining side effects are migrated.
func (w *FactsMutationWriter) ActivateLeaseTx(ctx context.Context, tx *sql.Tx, eventID, source, spaceID, id string, duration time.Duration) (*Lease, *Lease, error) {
	if err := validateFactIdentity(eventID, source, spaceID); err != nil {
		return nil, nil, err
	}
	if tx == nil {
		return nil, nil, errors.New("lease facts mutation: nil transaction")
	}
	before, found, err := w.manager.findLeaseTx(ctx, tx, id)
	if err != nil {
		return nil, nil, fmt.Errorf("lease facts mutation: read activate %s: %w", id, err)
	}
	if !found || before.Status != LeaseStatusOffered {
		return nil, nil, fmt.Errorf("%w: activate requires offered lease %s", ErrInvalidMutationState, id)
	}
	if before.ClientID != "" && bindingClient(ctx) != "" && before.ClientID != bindingClient(ctx) {
		return nil, nil, fmt.Errorf("%w: client identity changed", ErrInvalidMutationState)
	}
	if before.Generation == maxLeaseGeneration {
		return nil, nil, fmt.Errorf("%w: activate generation would overflow at %d", ErrInvalidMutationState, before.Generation)
	}
	now := time.Now().UTC()
	res, err := tx.ExecContext(ctx, `UPDATE dhcp_leases
		SET client_id=COALESCE(NULLIF(?,''),client_id),lease_start=?, lease_end=?, status=?, last_seen=datetime('now'), generation=generation+1
		WHERE id=? AND status=? AND generation < ?`,
		bindingClient(ctx), now.Format("2006-01-02T15:04:05Z"), now.Add(duration).Format("2006-01-02T15:04:05Z"),
		string(LeaseStatusActive), id, string(LeaseStatusOffered), maxLeaseGeneration)
	if err != nil {
		return nil, nil, fmt.Errorf("lease facts mutation: update activate %s: %w", id, err)
	}
	if rows, err := res.RowsAffected(); err != nil || rows != 1 {
		if err != nil {
			return nil, nil, fmt.Errorf("lease facts mutation: verify activate %s: %w", id, err)
		}
		return nil, nil, fmt.Errorf("%w: activate affected %d rows for lease %s", ErrInvalidMutationState, rows, id)
	}
	after, found, err := w.manager.findLeaseTx(ctx, tx, id)
	if err != nil || !found {
		if err == nil {
			err = errors.New("lease disappeared after activate")
		}
		return nil, nil, fmt.Errorf("lease facts mutation: read activated %s: %w", id, err)
	}
	// The hold belongs in this transaction, not beside it: the fact, the
	// binding and the fence that stops the address going to a second client
	// have to become visible together.
	if err := w.acquireHoldTx(ctx, tx, after, spaceID, now.Add(duration)); err != nil {
		return nil, nil, err
	}
	if err := w.enqueueMutationFact(ctx, tx, MutationCommand{Kind: MutationActivate, Before: before, After: after}, eventID, source, spaceID); err != nil {
		return nil, nil, err
	}
	return before, after, nil
}

// acquireHoldTx fences the address of a confirmed binding inside the caller's
// transaction. This is the production path: the facts writer, not the plain
// Manager, is what a served REQUEST goes through.
func (w *FactsMutationWriter) acquireHoldTx(ctx context.Context, tx *sql.Tx, l *Lease, spaceID string, safeReuse time.Time) error {
	if !w.manager.holds.AvailableTx(tx) || spaceID == "" || l == nil {
		return nil
	}
	ip := net.ParseIP(l.IPAddress)
	if ip == nil {
		return fmt.Errorf("hold: lease %s has an unparsable address %q", l.ID, l.IPAddress)
	}
	if _, err := w.manager.holds.Acquire(tx, spaceID, l.ID, ip, safeReuse); err != nil {
		return err
	}
	return nil
}

// RenewLease performs the active -> active transition and commits its fact in
// one transaction. It is opt-in and leaves the default Manager path unchanged.
func (w *FactsMutationWriter) RenewLease(ctx context.Context, eventID, source, spaceID, id string, duration time.Duration) (*Lease, error) {
	if err := validateFactIdentity(eventID, source, spaceID); err != nil {
		return nil, err
	}
	tx, err := w.manager.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("lease facts mutation: begin renew: %w", err)
	}
	before, after, err := w.RenewLeaseTx(ctx, tx, eventID, source, spaceID, id, duration)
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("lease facts mutation: commit renew: %w", err)
	}
	w.manager.auditBind(before, after)
	w.notifyPostCommit()
	return after, nil
}

// RenewLeaseTx performs renewal and fact enqueue without committing.
func (w *FactsMutationWriter) RenewLeaseTx(ctx context.Context, tx *sql.Tx, eventID, source, spaceID, id string, duration time.Duration) (*Lease, *Lease, error) {
	if err := validateFactIdentity(eventID, source, spaceID); err != nil {
		return nil, nil, err
	}
	if tx == nil {
		return nil, nil, errors.New("lease facts mutation: nil transaction")
	}
	before, found, err := w.manager.findLeaseTx(ctx, tx, id)
	if err != nil {
		return nil, nil, fmt.Errorf("lease facts mutation: read renew %s: %w", id, err)
	}
	if !found || before.Status != LeaseStatusActive {
		return nil, nil, fmt.Errorf("%w: renew requires active lease %s", ErrInvalidMutationState, id)
	}
	if before.ClientID != "" && bindingClient(ctx) != "" && before.ClientID != bindingClient(ctx) {
		return nil, nil, fmt.Errorf("%w: client identity changed", ErrInvalidMutationState)
	}
	if before.Generation == maxLeaseGeneration {
		return nil, nil, fmt.Errorf("%w: renew generation would overflow at %d", ErrInvalidMutationState, before.Generation)
	}
	now := time.Now().UTC()
	if _, err := tx.ExecContext(ctx, `UPDATE dhcp_leases
		SET client_id=COALESCE(NULLIF(?,''),client_id),lease_start=?, lease_end=?, status=?, last_seen=datetime('now'), generation=generation+1
		WHERE id=? AND status=? AND generation < ?`,
		bindingClient(ctx), now.Format("2006-01-02T15:04:05Z"), now.Add(duration).Format("2006-01-02T15:04:05Z"),
		string(LeaseStatusActive), id, string(LeaseStatusActive), maxLeaseGeneration); err != nil {
		return nil, nil, fmt.Errorf("lease facts mutation: update renew %s: %w", id, err)
	}
	after, found, err := w.manager.findLeaseTx(ctx, tx, id)
	if err != nil || !found {
		if err == nil {
			err = errors.New("lease disappeared after renew")
		}
		return nil, nil, fmt.Errorf("lease facts mutation: read renewed %s: %w", id, err)
	}
	// A renewal extends the promise, so the fence has to be extended with it.
	if err := w.acquireHoldTx(ctx, tx, after, spaceID, after.LeaseEndTime()); err != nil {
		return nil, nil, err
	}
	if err := w.enqueueMutationFact(ctx, tx, MutationCommand{Kind: MutationRenew, Before: before, After: after}, eventID, source, spaceID); err != nil {
		return nil, nil, err
	}
	return before, after, nil
}

// DeclineLease performs one active/offered -> conflict transition and commits
// its fact in one transaction. Unknown-address DECLINE tombstones use the
// explicit DeclineTombstone seam below because they have no prior lease snapshot.
func (w *FactsMutationWriter) DeclineLease(ctx context.Context, eventID, source, spaceID, id string, quarantine time.Duration) (*Lease, error) {
	if err := validateFactIdentity(eventID, source, spaceID); err != nil {
		return nil, err
	}
	tx, err := w.manager.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("lease facts mutation: begin decline: %w", err)
	}
	before, after, err := w.DeclineLeaseTx(ctx, tx, eventID, source, spaceID, id, quarantine)
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("lease facts mutation: commit decline: %w", err)
	}
	w.manager.auditDecline(before, after)
	w.notifyPostCommit()
	return after, nil
}

// DeclineLeaseTx performs conflict quarantine and fact enqueue without
// committing. The quarantine duration is supplied by the caller so this seam
// does not expose the legacy package constant.
func (w *FactsMutationWriter) DeclineLeaseTx(ctx context.Context, tx *sql.Tx, eventID, source, spaceID, id string, quarantine time.Duration) (*Lease, *Lease, error) {
	if err := validateFactIdentity(eventID, source, spaceID); err != nil {
		return nil, nil, err
	}
	if tx == nil {
		return nil, nil, errors.New("lease facts mutation: nil transaction")
	}
	if quarantine <= 0 {
		return nil, nil, errors.New("lease facts mutation: quarantine duration must be positive")
	}
	before, found, err := w.manager.findLeaseTx(ctx, tx, id)
	if err != nil {
		return nil, nil, fmt.Errorf("lease facts mutation: read decline %s: %w", id, err)
	}
	if !found || (before.Status != LeaseStatusActive && before.Status != LeaseStatusOffered) {
		return nil, nil, fmt.Errorf("%w: decline requires active or offered lease %s", ErrInvalidMutationState, id)
	}
	result, err := tx.ExecContext(ctx, `UPDATE dhcp_leases SET status=?, lease_end=?, last_seen=datetime('now')
		WHERE id=? AND status IN (?, ?)`, string(LeaseStatusConflict), time.Now().UTC().Add(quarantine).Format("2006-01-02T15:04:05Z"), id,
		string(LeaseStatusActive), string(LeaseStatusOffered))
	if err != nil {
		return nil, nil, fmt.Errorf("lease facts mutation: update decline %s: %w", id, err)
	}
	if rows, err := result.RowsAffected(); err != nil || rows != 1 {
		if err != nil {
			return nil, nil, fmt.Errorf("lease facts mutation: verify decline %s: %w", id, err)
		}
		return nil, nil, fmt.Errorf("%w: decline affected %d rows for lease %s", ErrInvalidMutationState, rows, id)
	}
	after, found, err := w.manager.findLeaseTx(ctx, tx, id)
	if err != nil || !found {
		if err == nil {
			err = errors.New("lease disappeared after decline")
		}
		return nil, nil, fmt.Errorf("lease facts mutation: read declined %s: %w", id, err)
	}
	if err := w.enqueueMutationFact(ctx, tx, MutationCommand{Kind: MutationDecline, Before: before, After: after}, eventID, source, spaceID); err != nil {
		return nil, nil, err
	}
	return before, after, nil
}

// DeclineTombstone creates an unknown-address conflict tombstone and commits its
// DECLINE fact atomically. The caller owns tombstoneID so retries can reuse the
// same durable lease identity; an empty eventID derives the same retry-stable
// event identity from that ID. This is opt-in and does not alter Manager.QuarantineIP.
func (w *FactsMutationWriter) DeclineTombstone(ctx context.Context, eventID, source, spaceID, tombstoneID, scopeID, ip, mac string, quarantine time.Duration) (*Lease, error) {
	if err := validateFactIdentity(eventID, source, spaceID); err != nil {
		return nil, err
	}
	if strings.TrimSpace(tombstoneID) == "" || strings.TrimSpace(scopeID) == "" || strings.TrimSpace(ip) == "" || strings.TrimSpace(mac) == "" {
		return nil, errors.New("lease facts mutation: tombstone ID, scope, IP, and MAC are required")
	}
	if quarantine <= 0 {
		return nil, errors.New("lease facts mutation: quarantine duration must be positive")
	}
	if strings.TrimSpace(eventID) == "" {
		identity, err := w.Identity(source, spaceID, MutationDecline, &Lease{ID: tombstoneID, Generation: 0})
		if err != nil {
			return nil, fmt.Errorf("lease facts mutation: derive tombstone event identity: %w", err)
		}
		eventID = identity.EventID
	}
	tx, err := w.manager.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("lease facts mutation: begin decline tombstone: %w", err)
	}
	tombstone, err := w.DeclineTombstoneTx(ctx, tx, eventID, source, spaceID, tombstoneID, scopeID, ip, mac, quarantine)
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("lease facts mutation: commit decline tombstone: %w", err)
	}
	w.manager.auditDecline(nil, tombstone)
	w.notifyPostCommit()
	return tombstone, nil
}

// DeclineTombstoneTx creates or reuses one unknown-address conflict tombstone
// and enqueues its fact without committing. The caller owns the transaction.
func (w *FactsMutationWriter) DeclineTombstoneTx(ctx context.Context, tx *sql.Tx, eventID, source, spaceID, tombstoneID, scopeID, ip, mac string, quarantine time.Duration) (*Lease, error) {
	if err := validateFactIdentity(eventID, source, spaceID); err != nil {
		return nil, err
	}
	if tx == nil {
		return nil, errors.New("lease facts mutation: nil transaction")
	}
	if strings.TrimSpace(tombstoneID) == "" || strings.TrimSpace(scopeID) == "" || strings.TrimSpace(ip) == "" || strings.TrimSpace(mac) == "" {
		return nil, errors.New("lease facts mutation: tombstone ID, scope, IP, and MAC are required")
	}
	if quarantine <= 0 {
		return nil, errors.New("lease facts mutation: quarantine duration must be positive")
	}
	existing, found, err := w.manager.findLeaseTx(ctx, tx, tombstoneID)
	if err != nil {
		return nil, fmt.Errorf("lease facts mutation: read decline tombstone %s: %w", tombstoneID, err)
	}
	if found {
		if existing.ScopeID != scopeID || existing.IPAddress != ip || existing.MACAddress != mac ||
			existing.Status != LeaseStatusConflict || existing.Generation != 0 {
			return nil, fmt.Errorf("%w: tombstone ID %s already belongs to a different lease", ErrInvalidMutationState, tombstoneID)
		}
		var factCount int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM dhcp_ipam_observation_events WHERE event_id=?`, eventID).Scan(&factCount); err != nil {
			return nil, fmt.Errorf("lease facts mutation: check decline tombstone fact %s: %w", tombstoneID, err)
		}
		if factCount > 0 {
			return existing, nil
		}
	} else {
		var heldID string
		err := tx.QueryRowContext(ctx, `SELECT id FROM dhcp_leases
			WHERE scope_id=? AND ip_address=? AND status IN (?, ?, ?) LIMIT 1`,
			scopeID, ip, string(LeaseStatusActive), string(LeaseStatusOffered), string(LeaseStatusConflict)).Scan(&heldID)
		if err == nil {
			return nil, fmt.Errorf("%w: decline tombstone address %s is already held by lease %s", ErrInvalidMutationState, ip, heldID)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("lease facts mutation: check decline tombstone address %s: %w", ip, err)
		}
		now := time.Now().UTC()
		if _, err := tx.ExecContext(ctx, `INSERT INTO dhcp_leases
			(id, scope_id, ip_address, mac_address, hostname, client_id,
			 lease_start, lease_end, status, last_seen, generation)
			VALUES (?, ?, ?, ?, '', '', ?, ?, ?, ?, 0)`,
			tombstoneID, scopeID, ip, mac,
			now.Format("2006-01-02T15:04:05Z"),
			now.Add(quarantine).Format("2006-01-02T15:04:05Z"),
			string(LeaseStatusConflict), now.Format("2006-01-02T15:04:05Z")); err != nil {
			return nil, fmt.Errorf("lease facts mutation: insert decline tombstone %s: %w", tombstoneID, err)
		}
		existing, found, err = w.manager.findLeaseTx(ctx, tx, tombstoneID)
		if err != nil || !found {
			if err == nil {
				err = errors.New("tombstone disappeared after insert")
			}
			return nil, fmt.Errorf("lease facts mutation: read inserted decline tombstone %s: %w", tombstoneID, err)
		}
	}
	if err := w.enqueueMutationFact(ctx, tx, MutationCommand{Kind: MutationDecline, After: existing}, eventID, source, spaceID); err != nil {
		return nil, err
	}
	return existing, nil
}

// ExpireLease performs one held -> expired transition and commits its fact in
// one transaction. Batch ExpireLeases remains the default compatibility path;
// this method is only the explicit migration seam for a caller that already
// owns per-lease expiry selection.
func (w *FactsMutationWriter) ExpireLease(ctx context.Context, eventID, source, spaceID, id string) (*Lease, error) {
	if err := validateFactIdentity(eventID, source, spaceID); err != nil {
		return nil, err
	}
	tx, err := w.manager.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("lease facts mutation: begin expire: %w", err)
	}
	before, after, err := w.ExpireLeaseTx(ctx, tx, eventID, source, spaceID, id)
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("lease facts mutation: commit expire: %w", err)
	}
	w.manager.auditExpire(before, after)
	w.notifyPostCommit()
	return after, nil
}

// ExpireLeaseTx performs one expiry and fact enqueue without committing.
func (w *FactsMutationWriter) ExpireLeaseTx(ctx context.Context, tx *sql.Tx, eventID, source, spaceID, id string) (*Lease, *Lease, error) {
	if err := validateFactIdentity(eventID, source, spaceID); err != nil {
		return nil, nil, err
	}
	if tx == nil {
		return nil, nil, errors.New("lease facts mutation: nil transaction")
	}
	before, found, err := w.manager.findLeaseTx(ctx, tx, id)
	if err != nil {
		return nil, nil, fmt.Errorf("lease facts mutation: read expire %s: %w", id, err)
	}
	if !found || (before.Status != LeaseStatusActive && before.Status != LeaseStatusOffered && before.Status != LeaseStatusConflict) {
		return nil, nil, fmt.Errorf("%w: expire requires held lease %s", ErrInvalidMutationState, id)
	}
	result, err := tx.ExecContext(ctx, `UPDATE dhcp_leases SET status=?, last_seen=datetime('now')
		WHERE id=? AND status IN (?, ?, ?)`, string(LeaseStatusExpired), id,
		string(LeaseStatusActive), string(LeaseStatusOffered), string(LeaseStatusConflict))
	if err != nil {
		return nil, nil, fmt.Errorf("lease facts mutation: update expire %s: %w", id, err)
	}
	if rows, err := result.RowsAffected(); err != nil || rows != 1 {
		if err == nil {
			err = fmt.Errorf("updated=%d rows", rows)
		}
		return nil, nil, fmt.Errorf("lease facts mutation: expire %s did not apply: %w", id, err)
	}
	after, found, err := w.manager.findLeaseTx(ctx, tx, id)
	if err != nil || !found {
		if err == nil {
			err = errors.New("lease disappeared after expire")
		}
		return nil, nil, fmt.Errorf("lease facts mutation: read expired %s: %w", id, err)
	}
	if err := w.enqueueMutationFact(ctx, tx, MutationCommand{Kind: MutationExpire, Before: before, After: after}, eventID, source, spaceID); err != nil {
		return nil, nil, err
	}
	return before, after, nil
}

// ReleaseLease performs the active/offered -> released transition and commits
// its fact atomically. It is an opt-in compatibility seam; the legacy
// Manager.ReleaseLease API remains unchanged.
func (w *FactsMutationWriter) ReleaseLease(ctx context.Context, eventID, source, spaceID, id string) (*Lease, error) {
	if err := validateFactIdentity(eventID, source, spaceID); err != nil {
		return nil, err
	}
	tx, err := w.manager.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("lease facts mutation: begin release: %w", err)
	}
	before, after, err := w.ReleaseLeaseTx(ctx, tx, eventID, source, spaceID, id)
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("lease facts mutation: commit release: %w", err)
	}
	w.manager.auditRelease(before, after)
	w.notifyPostCommit()
	return after, nil
}

// ReleaseLeaseTx performs release and fact enqueue without committing.
func (w *FactsMutationWriter) ReleaseLeaseTx(ctx context.Context, tx *sql.Tx, eventID, source, spaceID, id string) (*Lease, *Lease, error) {
	if err := validateFactIdentity(eventID, source, spaceID); err != nil {
		return nil, nil, err
	}
	if tx == nil {
		return nil, nil, errors.New("lease facts mutation: nil transaction")
	}
	before, found, err := w.manager.findLeaseTx(ctx, tx, id)
	if err != nil {
		return nil, nil, fmt.Errorf("lease facts mutation: read release %s: %w", id, err)
	}
	if !found || (before.Status != LeaseStatusActive && before.Status != LeaseStatusOffered) {
		return nil, nil, fmt.Errorf("%w: release requires active or offered lease %s", ErrInvalidMutationState, id)
	}
	result, err := tx.ExecContext(ctx, `UPDATE dhcp_leases SET status=?, last_seen=datetime('now')
		WHERE id=? AND status IN (?, ?)`, string(LeaseStatusReleased), id,
		string(LeaseStatusActive), string(LeaseStatusOffered))
	if err != nil {
		return nil, nil, fmt.Errorf("lease facts mutation: update release %s: %w", id, err)
	}
	if rows, err := result.RowsAffected(); err != nil || rows != 1 {
		if err != nil {
			return nil, nil, fmt.Errorf("lease facts mutation: verify release %s: %w", id, err)
		}
		return nil, nil, fmt.Errorf("%w: release affected %d rows for lease %s", ErrInvalidMutationState, rows, id)
	}
	after, found, err := w.manager.findLeaseTx(ctx, tx, id)
	if err != nil || !found {
		if err == nil {
			err = errors.New("lease disappeared after release")
		}
		return nil, nil, fmt.Errorf("lease facts mutation: read released %s: %w", id, err)
	}
	if err := w.enqueueMutationFact(ctx, tx, MutationCommand{Kind: MutationRelease, Before: before, After: after}, eventID, source, spaceID); err != nil {
		return nil, nil, err
	}
	return before, after, nil
}

func (w *FactsMutationWriter) enqueueMutationFact(ctx context.Context, tx *sql.Tx, command MutationCommand, eventID, source, spaceID string) error {
	if strings.TrimSpace(eventID) == "" {
		identity, err := w.Identity(source, spaceID, command.Kind, command.After)
		if err != nil {
			return fmt.Errorf("lease facts mutation: derive event identity: %w", err)
		}
		eventID = identity.EventID
	}
	sequence, err := w.allocator.SequenceForEventTx(ctx, tx, eventID)
	if err != nil {
		return fmt.Errorf("lease facts mutation: allocate sequence: %w", err)
	}
	event, err := command.FactEnvelope(eventID, source, spaceID, sequence, time.Now().UTC())
	if err != nil {
		return fmt.Errorf("lease facts mutation: build envelope: %w", err)
	}
	if err := w.outbox.EnqueueTx(ctx, tx, event); err != nil {
		return fmt.Errorf("lease facts mutation: enqueue %s: %w", eventID, err)
	}
	return nil
}

func (w *FactsMutationWriter) Identity(source, spaceID string, kind MutationKind, l *Lease) (MutationFactIdentity, error) {
	if l == nil {
		return MutationFactIdentity{}, errors.New("lease facts mutation: lease is required for identity")
	}
	return NewMutationFactIdentity(source, spaceID, kind, l.ID, l.Generation)
}

func validateFactIdentity(eventID, source, spaceID string) error {
	// EventID may be omitted: enqueueMutationFact derives the retry-stable ID
	// from the post-mutation snapshot. Source and space remain caller-owned
	// identity inputs and are always mandatory.
	if strings.TrimSpace(source) == "" || strings.TrimSpace(spaceID) == "" {
		return errors.New("lease facts mutation: source and space ID are required")
	}
	return nil
}

func (m *Manager) findLeaseTx(ctx context.Context, tx *sql.Tx, id string) (*Lease, bool, error) {
	l := &Lease{}
	var hostname, clientID sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT id, scope_id, ip_address, mac_address, hostname, client_id,
		lease_start, lease_end, status, last_seen, generation FROM dhcp_leases WHERE id=?`, id).
		Scan(&l.ID, &l.ScopeID, &l.IPAddress, &l.MACAddress, &hostname, &clientID,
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
