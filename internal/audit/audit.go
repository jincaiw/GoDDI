package audit

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// AuditLog represents an audit log entry.
type AuditLog struct {
	ID           string    `json:"id"`
	UserID       string    `json:"user_id,omitempty"`
	Username     string    `json:"username,omitempty"`
	Action       string    `json:"action"`
	ResourceType string    `json:"resource_type"`
	ResourceID   string    `json:"resource_id,omitempty"`
	Detail       string    `json:"detail,omitempty"`
	SourceIP     string    `json:"source_ip,omitempty"`
	UserAgent    string    `json:"user_agent,omitempty"`
	Success      bool      `json:"success"`
	CreatedAt    time.Time `json:"created_at"`
}

// LogEntry is used to create a new audit log entry.
type LogEntry struct {
	UserID       string
	Username     string
	Action       string
	ResourceType string
	ResourceID   string
	Detail       string
	SourceIP     string
	UserAgent    string
	Success      bool
}

// AuditFilter is used to filter audit logs.
type AuditFilter struct {
	UserID       string
	ResourceType string
	Action       string
	StartTime    *time.Time
	EndTime      *time.Time
	Page         int
	PageSize     int
}

// AuditManager manages audit logging.
type AuditManager struct {
	db *sql.DB
}

// NewAuditManager creates a new AuditManager.
func NewAuditManager(db *sql.DB) *AuditManager {
	return &AuditManager{db: db}
}

// Log creates a new audit log entry with a chained hash.
//
// entry_hash covers this row's content plus the previous row's hash, so
// editing any middle row breaks the chain from that point onward. Both the
// read of the previous hash and the insert happen in one transaction: with a
// single connection, two concurrent writers that each read before either
// wrote would otherwise fork the chain and silently lose one entry.
func (am *AuditManager) Log(entry LogEntry) error {
	id := uuid.New().String()
	created := time.Now().UTC().Format(time.RFC3339)

	tx, err := am.db.Begin()
	if err != nil {
		return fmt.Errorf("beginning audit log: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var prevHash string
	if err := tx.QueryRow(`
		SELECT COALESCE(entry_hash, '') FROM audit_logs
		ORDER BY rowid DESC LIMIT 1`).Scan(&prevHash); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("reading the previous audit hash: %w", err)
	}

	hash := auditEntryHash(prevHash, id, entry, created)
	if _, err := tx.Exec(`
		INSERT INTO audit_logs (id, user_id, username, action, resource_type, resource_id,
			detail, source_ip, user_agent, success, created_at, entry_hash, prev_hash)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, entry.UserID, entry.Username, entry.Action, entry.ResourceType,
		entry.ResourceID, entry.Detail, entry.SourceIP, entry.UserAgent,
		entry.Success, created, hash, prevHash,
	); err != nil {
		return fmt.Errorf("inserting audit log: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing audit log: %w", err)
	}
	return nil
}

// auditEntryHash computes the chain link. A stable separator keeps field
// boundaries unambiguous, so ("ab","c") and ("a","bc") cannot collide.
func auditEntryHash(prev, id string, e LogEntry, created string) string {
	h := sha256.New()
	for _, part := range []string{
		prev, id, e.UserID, e.Username, e.Action, e.ResourceType,
		e.ResourceID, e.Detail, e.SourceIP, e.UserAgent,
		strconv.FormatBool(e.Success), created,
	} {
		_, _ = h.Write([]byte(part))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// QueryLogs queries audit logs with filtering and pagination.
func (am *AuditManager) QueryLogs(filter AuditFilter) ([]AuditLog, int64, error) {
	if filter.Page < 1 {
		filter.Page = 1
	}
	if filter.PageSize < 1 {
		filter.PageSize = 20
	}
	if filter.PageSize > 100 {
		filter.PageSize = 100
	}
	if filter.Page > 1000 {
		filter.Page = 1000
	}

	// Build the WHERE clause
	where := "WHERE 1=1"
	args := []interface{}{}

	if filter.UserID != "" {
		where += " AND user_id = ?"
		args = append(args, filter.UserID)
	}
	if filter.ResourceType != "" {
		where += " AND resource_type = ?"
		args = append(args, filter.ResourceType)
	}
	if filter.Action != "" {
		where += " AND action = ?"
		args = append(args, filter.Action)
	}
	if filter.StartTime != nil {
		where += " AND created_at >= ?"
		args = append(args, filter.StartTime.UTC().Format(time.RFC3339))
	}
	if filter.EndTime != nil {
		// Half-open [start, end): a row exactly at the boundary belongs to the
		// next window, not to both.
		where += " AND created_at < ?"
		args = append(args, filter.EndTime.UTC().Format(time.RFC3339))
	}

	// Count total
	var total int64
	countQuery := fmt.Sprintf("SELECT COUNT(*) FROM audit_logs %s", where)
	err := am.db.QueryRow(countQuery, args...).Scan(&total)
	if err != nil {
		return nil, 0, fmt.Errorf("counting audit logs: %w", err)
	}

	// Query with pagination
	offset := (filter.Page - 1) * filter.PageSize
	query := fmt.Sprintf(`
		SELECT id, user_id, username, action, resource_type, resource_id,
			detail, source_ip, user_agent, success, created_at
		FROM audit_logs %s ORDER BY created_at DESC LIMIT ? OFFSET ?`, where)

	queryArgs := append(args, filter.PageSize, offset)
	rows, err := am.db.Query(query, queryArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("querying audit logs: %w", err)
	}
	defer rows.Close()

	var logs []AuditLog
	for rows.Next() {
		var l AuditLog
		var createdAt string
		var userID, username, resourceID, detail, sourceIP, userAgent sql.NullString

		if err := rows.Scan(&l.ID, &userID, &username, &l.Action, &l.ResourceType,
			&resourceID, &detail, &sourceIP, &userAgent, &l.Success, &createdAt,
		); err != nil {
			return nil, 0, fmt.Errorf("scanning audit log: %w", err)
		}

		if userID.Valid {
			l.UserID = userID.String
		}
		if username.Valid {
			l.Username = username.String
		}
		if resourceID.Valid {
			l.ResourceID = resourceID.String
		}
		if detail.Valid {
			l.Detail = detail.String
		}
		if sourceIP.Valid {
			l.SourceIP = sourceIP.String
		}
		if userAgent.Valid {
			l.UserAgent = userAgent.String
		}
		createdAtTime, err := time.Parse(time.RFC3339, createdAt)
		createdAtTime = createdAtTime.UTC()
		if err != nil {
			// Schema guarantees RFC3339, but a corrupted row should not
			// silently disappear from the result set. Log and zero the
			// timestamp so the operator can spot the bad row in the DB.
			slog.Warn("audit: invalid created_at format, using zero time",
				"row_id", l.ID, "raw", createdAt, "error", err)
		}
		l.CreatedAt = createdAtTime

		logs = append(logs, l)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterating audit logs: %w", err)
	}

	return logs, total, nil
}

// LogLogin records a login attempt in the login_history table.
func (am *AuditManager) LogLogin(userID, username, authType, sourceIP, userAgent string, success bool, reason string) error {
	id := uuid.New().String()
	var nullableUserID interface{}
	if userID != "" {
		nullableUserID = userID
	}
	_, err := am.db.Exec(`
		INSERT INTO login_history (id, user_id, username, auth_type, source_ip, user_agent, success, reason, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, nullableUserID, username, authType, sourceIP, userAgent, success, reason,
		time.Now().UTC().Format(time.RFC3339),
	)
	if err != nil {
		return fmt.Errorf("inserting login history: %w", err)
	}
	return nil
}

// QueryLoginHistory queries login history with pagination.
func (am *AuditManager) QueryLoginHistory(userID string, page, pageSize int) ([]map[string]interface{}, int64, error) {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 20
	}
	if pageSize > 100 {
		pageSize = 100
	}
	// Cap the page number itself so a malicious caller cannot trigger an
	// extremely large OFFSET (which on SQLite is O(n) and may DoS the DB).
	if page > 1000 {
		page = 1000
	}

	where := "WHERE 1=1"
	args := []interface{}{}

	if userID != "" {
		where += " AND user_id = ?"
		args = append(args, userID)
	}

	// Count total
	var total int64
	countQuery := fmt.Sprintf("SELECT COUNT(*) FROM login_history %s", where)
	err := am.db.QueryRow(countQuery, args...).Scan(&total)
	if err != nil {
		return nil, 0, fmt.Errorf("counting login history: %w", err)
	}

	// Query with pagination
	offset := (page - 1) * pageSize
	query := fmt.Sprintf(`
		SELECT id, user_id, username, auth_type, source_ip, user_agent, success, reason, created_at
		FROM login_history %s ORDER BY created_at DESC LIMIT ? OFFSET ?`, where)

	queryArgs := append(args, pageSize, offset)
	rows, err := am.db.Query(query, queryArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("querying login history: %w", err)
	}
	defer rows.Close()

	var history []map[string]interface{}
	for rows.Next() {
		var id, username, authType, createdAt string
		// source_ip, user_agent and reason are nullable: a CLI login sends no
		// user agent, a local login may have no address, and a successful
		// login has no failure reason. Scanning NULL into a string failed the
		// whole page, so one ordinary entry hid all the rest.
		var sourceIP, userAgent, reason sql.NullString
		var userID sql.NullString
		var success bool

		if err := rows.Scan(&id, &userID, &username, &authType, &sourceIP, &userAgent, &success, &reason, &createdAt); err != nil {
			return nil, 0, fmt.Errorf("scanning login history: %w", err)
		}

		entry := map[string]interface{}{
			"id":         id,
			"username":   username,
			"auth_type":  authType,
			"source_ip":  sourceIP.String,
			"user_agent": userAgent.String,
			"success":    success,
			"reason":     reason.String,
			"created_at": createdAt,
		}
		if userID.Valid {
			entry["user_id"] = userID.String
		}

		history = append(history, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterating login history: %w", err)
	}

	return history, total, nil
}

// ChainRow is one durable audit row plus the hashes that bind it to its
// neighbours. It is exported so an independent anchor checker can verify a
// chain without trusting the writer.
type ChainRow struct {
	ID        string
	PrevHash  string
	EntryHash string
	Created   string
	Entry     LogEntry
}

// EntryHash exposes the canonical chain link calculation to an independent
// verifier. It never changes the stored row; it only recomputes what a row
// would have to hash to in order to remain linked.
func EntryHash(prev, id string, e LogEntry, created string) string {
	return auditEntryHash(prev, id, e, created)
}

// ChainRows reads the durable audit chain in write order.
func (am *AuditManager) ChainRows() ([]ChainRow, error) {
	rows, err := am.db.Query(`
		SELECT id, COALESCE(prev_hash, ''), COALESCE(entry_hash, ''),
		       COALESCE(user_id, ''), COALESCE(username, ''), action,
		       COALESCE(resource_type, ''), COALESCE(resource_id, ''),
		       COALESCE(detail, ''), COALESCE(source_ip, ''),
		       COALESCE(user_agent, ''), success, created_at
		FROM audit_logs ORDER BY rowid`)
	if err != nil {
		return nil, fmt.Errorf("reading the audit chain: %w", err)
	}
	defer rows.Close()
	out := make([]ChainRow, 0)
	for rows.Next() {
		var row ChainRow
		if err := rows.Scan(&row.ID, &row.PrevHash, &row.EntryHash,
			&row.Entry.UserID, &row.Entry.Username, &row.Entry.Action,
			&row.Entry.ResourceType, &row.Entry.ResourceID, &row.Entry.Detail,
			&row.Entry.SourceIP, &row.Entry.UserAgent, &row.Entry.Success,
			&row.Created); err != nil {
			return nil, fmt.Errorf("scanning the audit chain: %w", err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating the audit chain: %w", err)
	}
	return out, nil
}

// VerifyExternalAnchor recomputes every link and then compares the final head
// with an anchor kept outside this database. A local attacker can rewrite the
// whole chain, but cannot make that independent anchor agree.
func VerifyExternalAnchor(rows []ChainRow, anchor string) error {
	if len(rows) == 0 {
		return errors.New("audit: empty chain")
	}
	if anchor == "" {
		return errors.New("audit: missing external anchor")
	}
	prev := ""
	for i, row := range rows {
		if row.PrevHash != prev {
			return fmt.Errorf("audit: broken prev_hash at row %d", i)
		}
		want := auditEntryHash(prev, row.ID, row.Entry, row.Created)
		if row.EntryHash != want {
			return fmt.Errorf("audit: broken entry_hash at row %d", i)
		}
		prev = row.EntryHash
	}
	if prev != anchor {
		return fmt.Errorf("audit: external anchor mismatch")
	}
	return nil
}

// ErrTimeRange marks a time filter the caller must refuse. R11-006/R11-007:
// a range the server cannot interpret must be an error, never a silent
// "no filter" that returns every row.
var ErrTimeRange = errors.New("audit: invalid time range")

// DayRange converts a local calendar day in an IANA zone into the half-open
// UTC range [start, end). The length is 23h or 25h across a DST boundary,
// because both midnights are resolved in the zone rather than by adding 24h.
func DayRange(day, zone string) (time.Time, time.Time, error) {
	if strings.TrimSpace(zone) == "" {
		return time.Time{}, time.Time{}, fmt.Errorf(
			"%w: a local day needs an explicit IANA zone", ErrTimeRange)
	}
	loc, err := time.LoadLocation(zone)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("%w: unknown zone %q", ErrTimeRange, zone)
	}
	parsed, err := time.Parse("2006-01-02", day)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("%w: day must be YYYY-MM-DD", ErrTimeRange)
	}
	start := time.Date(parsed.Year(), parsed.Month(), parsed.Day(), 0, 0, 0, 0, loc)
	if start.Day() != parsed.Day() {
		// The local midnight does not exist: a DST gap swallowed it.
		return time.Time{}, time.Time{}, fmt.Errorf(
			"%w: %s has no local midnight in %s", ErrTimeRange, day, zone)
	}
	end := time.Date(parsed.Year(), parsed.Month(), parsed.Day()+1, 0, 0, 0, 0, loc)
	return start.UTC(), end.UTC(), nil
}

// ParseInstant accepts an RFC3339 instant only when it carries an explicit
// offset. A bare local time is refused: the server cannot know its zone, and
// guessing would silently shift a security window.
func ParseInstant(raw string) (time.Time, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}, fmt.Errorf("%w: empty instant", ErrTimeRange)
	}
	t, err := time.Parse(time.RFC3339, trimmed)
	if err != nil {
		return time.Time{}, fmt.Errorf(
			"%w: %q is not RFC3339 with an explicit offset", ErrTimeRange, raw)
	}
	return t.UTC(), nil
}
