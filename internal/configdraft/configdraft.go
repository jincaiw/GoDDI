// Package configdraft holds a change an operator is still working on.
//
// A draft is deliberately not a revision. A revision is a version of a
// resource, and an unreleased one still reads as one; a draft is a change set
// nobody has committed, and nothing that serves traffic may ever read it.
// Keeping them apart is what makes "the live configuration did not change"
// true by construction rather than by careful ordering.
package configdraft

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// Errors are refusals, not warnings. Each maps to a distinct HTTP status so a
// caller can tell "you must rebase" from "you must re-validate".
var (
	// ErrNotFound means no such draft, or none this caller may see.
	ErrNotFound = errors.New("config draft not found")
	// ErrVersionMismatch means the caller edited a version it did not read.
	// It is a precondition failure, never a silent rebase.
	ErrVersionMismatch = errors.New("config draft version mismatch")
	// ErrValidationRequired means the draft changed since it was validated.
	ErrValidationRequired = errors.New("config draft must be re-validated")
	// ErrValidationExpired means the validation is past its window.
	ErrValidationExpired = errors.New("config draft validation has expired")
	// ErrBaseMoved means the active revision is no longer the one the draft
	// was started from.
	ErrBaseMoved = errors.New("config draft base revision has moved")
	// ErrContentMismatch means the content hash does not describe this cut.
	ErrContentMismatch = errors.New("config draft content hash mismatch")
)

// Draft is one in-progress change set.
type Draft struct {
	ID           string          `json:"draft_id"`
	ResourceType string          `json:"resource_type"`
	ResourceID   string          `json:"resource_id"`
	BaseRevision int64           `json:"base_revision"`
	Version      int64           `json:"draft_version"`
	Content      json.RawMessage `json:"content"`
	ContentHash  string          `json:"content_hash"`
	Actor        string          `json:"actor"`
	CreatedAt    string          `json:"created_at"`
	UpdatedAt    string          `json:"updated_at"`
}

// ETag is the CAS token a caller must echo. It names the draft and the version
// together, so a token cannot be replayed against a different draft.
// ETag returns the contract's CAS token: a quoted three-part value. The
// quotes are part of the token -- the v2 X-Draft-If-Match and X-Draft-ETag
// patterns both require them. An unquoted value would be rejected by a client
// that feeds the ETag it just received straight back into the next edit.
func (d *Draft) ETag() string { return fmt.Sprintf(`"d:%s:%d"`, d.ID, d.Version) }

// Validation is a fact about one cut of a draft.
type Validation struct {
	ID           string `json:"validation_id"`
	DraftID      string `json:"draft_id"`
	DraftVersion int64  `json:"draft_version"`
	ContentHash  string `json:"content_hash"`
	BaseRevision int64  `json:"base_revision"`
	Valid        bool   `json:"valid"`
	Errors       string `json:"errors,omitempty"`
	Actor        string `json:"actor"`
	ExpiresAt    string `json:"expires_at"`
	CreatedAt    string `json:"created_at"`
}

// Service owns the draft tables.
type Service struct {
	db *sql.DB
	// ValidationWindow is how long a validation stays usable. It is short on
	// purpose: a validation is a statement about the world at one moment, and
	// live leases and permissions move.
	ValidationWindow time.Duration
}

func New(db *sql.DB) *Service {
	return &Service{db: db, ValidationWindow: 15 * time.Minute}
}

// HashContent canonicalises content so the same change always hashes the same
// way. json.Marshal of a decoded value is not stable across key orders, so the
// raw bytes are re-encoded through a map.
func HashContent(raw json.RawMessage) (string, error) {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", fmt.Errorf("config draft: content is not JSON: %w", err)
	}
	canonical, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("config draft: canonicalise: %w", err)
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}

// Create starts a draft bound to the current active revision.
func (s *Service) Create(resourceType, resourceID string, baseRevision int64, content json.RawMessage, actor string) (*Draft, error) {
	hash, err := HashContent(content)
	if err != nil {
		return nil, err
	}
	d := &Draft{
		ID: uuid.New().String(), ResourceType: resourceType, ResourceID: resourceID,
		BaseRevision: baseRevision, Version: 1, Content: content,
		ContentHash: hash, Actor: actor,
	}
	if _, err := s.db.Exec(`
		INSERT INTO config_drafts
			(draft_id, resource_type, resource_id, base_revision, version, content, content_hash, actor)
		VALUES (?, ?, ?, ?, 1, ?, ?, ?)`,
		d.ID, d.ResourceType, d.ResourceID, d.BaseRevision, string(d.Content), d.ContentHash, d.Actor); err != nil {
		return nil, fmt.Errorf("config draft: create: %w", err)
	}
	return s.Get(d.ID)
}

// Get reads one draft. A draft is invisible without its id, which is what
// keeps one operator's in-progress work out of another's view.
func (s *Service) Get(id string) (*Draft, error) {
	d := &Draft{}
	var content string
	err := s.db.QueryRow(`
		SELECT draft_id, resource_type, resource_id, base_revision, version, content,
		       content_hash, actor, created_at, updated_at
		FROM config_drafts WHERE draft_id = ?`, id).
		Scan(&d.ID, &d.ResourceType, &d.ResourceID, &d.BaseRevision, &d.Version,
			&content, &d.ContentHash, &d.Actor, &d.CreatedAt, &d.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	if err != nil {
		return nil, err
	}
	d.Content = json.RawMessage(content)
	return d, nil
}

// Update replaces a draft's content and advances its version.
//
// The version the caller read must be named. A mismatch is refused rather than
// rebased: a silent rebase would apply a change designed for content the caller
// never saw. A refused update leaves the draft exactly as it was.
func (s *Service) Update(id string, expectedVersion int64, content json.RawMessage, actor string) (*Draft, error) {
	hash, err := HashContent(content)
	if err != nil {
		return nil, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var current int64
	err = tx.QueryRow(`SELECT version FROM config_drafts WHERE draft_id = ?`, id).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	if err != nil {
		return nil, err
	}
	if current != expectedVersion {
		return nil, fmt.Errorf("%w: draft is at version %d, the caller read %d",
			ErrVersionMismatch, current, expectedVersion)
	}
	res, err := tx.Exec(`
		UPDATE config_drafts SET content = ?, content_hash = ?, version = version + 1,
			actor = ?, updated_at = datetime('now')
		WHERE draft_id = ? AND version = ?`,
		string(content), hash, actor, id, expectedVersion)
	if err != nil {
		return nil, err
	}
	// A second writer that won between the read and the write leaves zero rows
	// affected. That is the same conflict, reported after the fact.
	if n, err := res.RowsAffected(); err != nil {
		return nil, err
	} else if n != 1 {
		return nil, fmt.Errorf("%w: another writer advanced the draft", ErrVersionMismatch)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.Get(id)
}

// Validate records a verdict about the current cut of a draft.
//
// A validation does not change the draft: it is a statement about a cut, not an
// edit of one. It names the version and content hash it was computed against,
// so a later edit makes it unusable rather than leaving a stale "valid".
func (s *Service) Validate(id string, valid bool, errs string, actor string) (*Validation, error) {
	d, err := s.Get(id)
	if err != nil {
		return nil, err
	}
	v := &Validation{
		ID: uuid.New().String(), DraftID: d.ID, DraftVersion: d.Version,
		ContentHash: d.ContentHash, BaseRevision: d.BaseRevision,
		Valid: valid, Errors: errs, Actor: actor,
		ExpiresAt: time.Now().UTC().Add(s.ValidationWindow).Format("2006-01-02T15:04:05Z"),
	}
	if _, err := s.db.Exec(`
		INSERT INTO config_draft_validations
			(validation_id, draft_id, draft_version, content_hash, base_revision, valid, errors, actor, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		v.ID, v.DraftID, v.DraftVersion, v.ContentHash, v.BaseRevision,
		v.Valid, v.Errors, v.Actor, v.ExpiresAt); err != nil {
		return nil, fmt.Errorf("config draft: record validation: %w", err)
	}
	return v, nil
}

// PublishCheck is what a publish must satisfy before the change may be
// committed. It re-verifies everything that could have moved since the
// operator looked: the draft version, the content, the validation, its window,
// and the base.
func (s *Service) PublishCheck(id string, expectedVersion int64, validationID, contentHash string, activeRevision int64, now time.Time) (*Draft, error) {
	d, err := s.Get(id)
	if err != nil {
		return nil, err
	}
	if d.Version != expectedVersion {
		return nil, fmt.Errorf("%w: draft is at version %d, the publish named %d",
			ErrVersionMismatch, d.Version, expectedVersion)
	}
	if d.ContentHash != contentHash {
		return nil, fmt.Errorf("%w: the publish named %s, the draft holds %s",
			ErrContentMismatch, contentHash, d.ContentHash)
	}
	if d.BaseRevision != activeRevision {
		return nil, fmt.Errorf("%w: the draft was started at %d, active is %d",
			ErrBaseMoved, d.BaseRevision, activeRevision)
	}

	v := &Validation{}
	var valid bool
	var expires string
	err = s.db.QueryRow(`
		SELECT validation_id, draft_id, draft_version, content_hash, base_revision, valid, expires_at
		FROM config_draft_validations WHERE validation_id = ?`, validationID).
		Scan(&v.ID, &v.DraftID, &v.DraftVersion, &v.ContentHash, &v.BaseRevision, &valid, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: no validation %s", ErrValidationRequired, validationID)
	}
	if err != nil {
		return nil, err
	}
	if v.DraftID != d.ID || v.DraftVersion != d.Version || v.ContentHash != d.ContentHash {
		// The draft moved after the validation was computed, so the verdict
		// describes a cut that no longer exists.
		return nil, fmt.Errorf("%w: validation %s describes version %d, the draft is at %d",
			ErrValidationRequired, validationID, v.DraftVersion, d.Version)
	}
	if !valid {
		return nil, fmt.Errorf("%w: validation %s reported errors: %s",
			ErrValidationRequired, validationID, v.Errors)
	}
	expiresAt, err := time.Parse("2006-01-02T15:04:05Z", expires)
	if err != nil {
		return nil, fmt.Errorf("config draft: validation %s has an unreadable expiry: %w", validationID, err)
	}
	if now.After(expiresAt) {
		return nil, fmt.Errorf("%w: validation %s expired at %s", ErrValidationExpired, validationID, expires)
	}
	return d, nil
}

// Delete discards an uncommitted draft. A published draft is an audit record
// and is refused: deleting it would erase the trace of what was published.
func (s *Service) Delete(id string) error {
	if s.PublishedRevision(id) != 0 {
		return ErrAlreadyPublished
	}
	res, err := s.db.Exec(`DELETE FROM config_drafts WHERE draft_id = ?`, id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	return nil
}

// List returns the drafts for one resource.
func (s *Service) List(resourceType, resourceID string) ([]Draft, error) {
	rows, err := s.db.Query(`
		SELECT draft_id, resource_type, resource_id, base_revision, version, content,
		       content_hash, actor, created_at, updated_at
		FROM config_drafts WHERE resource_type = ? AND resource_id = ?
		ORDER BY updated_at DESC`, resourceType, resourceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Draft
	for rows.Next() {
		var d Draft
		var content string
		if err := rows.Scan(&d.ID, &d.ResourceType, &d.ResourceID, &d.BaseRevision,
			&d.Version, &content, &d.ContentHash, &d.Actor, &d.CreatedAt, &d.UpdatedAt); err != nil {
			return nil, err
		}
		d.Content = json.RawMessage(content)
		out = append(out, d)
	}
	return out, rows.Err()
}

// CreateFromContent starts a draft from content an operator did not type --
// a rollback restores a historical revision. It satisfies
// configver.DraftCreator, so the revision store can produce a draft without
// depending on these tables.
func (s *Service) CreateFromContent(resourceType, resourceID string, baseRevision int64, content json.RawMessage, actor, note string) (string, error) {
	d, err := s.Create(resourceType, resourceID, baseRevision, content, actor)
	if err != nil {
		return "", err
	}
	// The note explains where the content came from, which is the one thing a
	// reviewer cannot infer from a draft that looks identical to a hand-typed
	// one.
	if note != "" {
		if _, err := s.db.Exec(
			`UPDATE config_drafts SET actor = ? WHERE draft_id = ?`,
			actor+": "+note, d.ID); err != nil {
			return "", fmt.Errorf("config draft: record the origin note: %w", err)
		}
	}
	return d.ID, nil
}

// ValidationsFor returns the validation records for one draft, newest first.
func (s *Service) ValidationsFor(draftID string) ([]Validation, error) {
	rows, err := s.db.Query(`
		SELECT validation_id, draft_id, draft_version, content_hash, base_revision,
		       valid, errors, actor, expires_at, created_at
		FROM config_draft_validations WHERE draft_id = ?
		ORDER BY rowid DESC`, draftID)
	if err != nil {
		return nil, fmt.Errorf("config draft: list validations: %w", err)
	}
	defer rows.Close()
	var out []Validation
	for rows.Next() {
		var v Validation
		if err := rows.Scan(&v.ID, &v.DraftID, &v.DraftVersion, &v.ContentHash,
			&v.BaseRevision, &v.Valid, &v.Errors, &v.Actor, &v.ExpiresAt, &v.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// DB exposes the store handle for callers that must write auxiliary records
// (such as the v2 idempotency key) in the same database. It is read-only in
// the sense that it hands out the handle; callers must not close it.
func (s *Service) DB() *sql.DB { return s.db }

// ErrCutMoved means the validation request named a version or content hash
// that no longer describes the draft. A validation is a statement about an
// immutable cut; validating a cut that has since changed would attach a
// verdict to content nobody checked.
var ErrCutMoved = errors.New("config draft: the named cut is no longer current")

// ValidateCut validates a specific immutable cut. It refuses if the draft's
// current version or content hash differs from what the caller named.
func (s *Service) ValidateCut(id string, version int64, contentHash string, valid bool, errs, actor string) (*Validation, error) {
	d, err := s.Get(id)
	if err != nil {
		return nil, err
	}
	if d.Version != version || d.ContentHash != contentHash {
		return nil, fmt.Errorf("%w: draft is at version %d hash %s, the caller named %d %s",
			ErrCutMoved, d.Version, d.ContentHash, version, contentHash)
	}
	return s.Validate(id, valid, errs, actor)
}

// ErrAlreadyPublished means a draft produced a revision and can no longer be
// discarded: it is an audit record of what was published, not scratch work.
var ErrAlreadyPublished = errors.New("config draft: draft was published and cannot be discarded")

// MarkPublished records the revision a draft produced. Once set, the draft is
// immutable as an audit record.
func (s *Service) MarkPublished(id string, revision int64) error {
	res, err := s.db.Exec(`
		UPDATE config_drafts SET published_revision = ?
		WHERE draft_id = ? AND published_revision IS NULL`, revision, id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrAlreadyPublished
	}
	return nil
}

// PublishedRevision returns the revision this draft produced, or 0 if it has
// not been published.
func (s *Service) PublishedRevision(id string) int64 {
	var rev sql.NullInt64
	if err := s.db.QueryRow(
		`SELECT published_revision FROM config_drafts WHERE draft_id = ?`, id).Scan(&rev); err != nil {
		return 0
	}
	if rev.Valid {
		return rev.Int64
	}
	return 0
}
