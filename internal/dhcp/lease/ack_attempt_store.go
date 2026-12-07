package lease

import (
	"database/sql"
	"fmt"
	"time"

	"github.com/jincaiw/GoDDI/internal/dhcp/ackattempt"
)

// AckAttemptStore persists the durable attempt behind a DHCP ACK.
//
// It is deliberately append-only: an attempt is a promise the server already
// made, so rewriting one would change history rather than record it. The
// UNIQUE(lease_id, lease_version) constraint in the migration is what stops a
// retransmission from minting a second, later window for the same commitment.
type AckAttemptStore struct{ db *sql.DB }

func NewAckAttemptStore(db *sql.DB) *AckAttemptStore { return &AckAttemptStore{db: db} }

// RecordAttempt writes one attempt. A duplicate for the same lease version is
// an error rather than an update: the caller must decide whether to mint a new
// promise (a new version) or stay silent.
func (s *AckAttemptStore) RecordAttempt(a ackattempt.Attempt) error {
	if err := a.Validate(); err != nil {
		return err
	}
	_, err := s.db.Exec(`
		INSERT INTO dhcp_ack_attempt
			(attempt_id, lease_id, lease_version, latest_send_ms, lease_duration_s,
			 network_margin_ms, safe_reuse_ms, created_ms)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		attemptID(a), a.LeaseID, a.LeaseVersion,
		a.LatestSend.UnixMilli(), int64(a.LeaseDuration/time.Second),
		a.NetworkMargin.Milliseconds(), a.SafeReuse.UnixMilli(),
		time.Now().UTC().UnixMilli())
	if err != nil {
		return fmt.Errorf("record ack attempt for %s v%d: %w", a.LeaseID, a.LeaseVersion, err)
	}
	return nil
}

// Lookup returns the recorded attempt for a lease version, or nil when none was
// made. A missing row means the server never promised anything, which is not
// the same as a promise that expired.
func (s *AckAttemptStore) Lookup(leaseID string, leaseVersion int64) (*ackattempt.Attempt, error) {
	var latestMs, durationS, marginMs, safeMs int64
	err := s.db.QueryRow(`
		SELECT latest_send_ms, lease_duration_s, network_margin_ms, safe_reuse_ms
		FROM dhcp_ack_attempt WHERE lease_id = ? AND lease_version = ?`,
		leaseID, leaseVersion).Scan(&latestMs, &durationS, &marginMs, &safeMs)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	a := ackattempt.Attempt{
		LeaseID:       leaseID,
		LeaseVersion:  leaseVersion,
		LatestSend:    time.UnixMilli(latestMs).UTC(),
		LeaseDuration: time.Duration(durationS) * time.Second,
		NetworkMargin: time.Duration(marginMs) * time.Millisecond,
		SafeReuse:     time.UnixMilli(safeMs).UTC(),
	}
	if err := a.Validate(); err != nil {
		return nil, fmt.Errorf("stored attempt for %s v%d is invalid: %w", leaseID, leaseVersion, err)
	}
	return &a, nil
}

func attemptID(a ackattempt.Attempt) string {
	return fmt.Sprintf("%s/%d", a.LeaseID, a.LeaseVersion)
}
