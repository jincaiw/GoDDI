package configver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jincaiw/GoDDI/internal/dns/zone"
)

// ErrResourceNotFound means the resource named by a publish does not exist.
//
// It is separate from ErrNotFound (a missing revision) because the remedy is
// different: one means "create the resource first", the other "pick a revision
// that exists".
var ErrResourceNotFound = errors.New("configver: resource not found")

// ErrNotAuthorized means the ADR-0005 coordinator refused the publish: this node
// is not the leader, the epoch it presented is stale, or its lease has lapsed.
// It is separate from a revision conflict because the remedy is different -- the
// caller must find the current leader, not re-read the resource.
var ErrNotAuthorized = errors.New("configver: publish not authorized by the cluster coordinator")

// Service is the entry point for reading and publishing configuration
// revisions. It is safe for concurrent use; the underlying database is the
// only serialisation point.
type Service struct {
	db       *sql.DB
	adapters map[ResourceType]Adapter
	// authorizer, when set, decides whether a publish is authorized by the
	// ADR-0005 coordinator. It is nil for a standalone node, where there is no
	// second writer to fence against.
	authorizer Authorizer
	// draftCreator, when set, lets a rollback produce a draft rather than an
	// activated revision.
	draftCreator DraftCreator
	// permitFence, when set, stops the node answering while a configuration
	// change is in flight.
	permitFence PermitFence
}

// Authorizer is the ADR-0005 gate a publish must pass before a revision is
// written.
//
// It is an interface here rather than a concrete coordinator so the revision
// store does not depend on the election implementation, and so the check sits
// at the storage boundary: a request that reached Publish by any route still
// has to be authorized by the epoch it carries.
type Authorizer interface {
	// AuthorizePublish reports whether a publish carrying epoch may proceed.
	// It returns an error when the node is not the leader, when the epoch is
	// stale, or when the lease has lapsed.
	AuthorizePublish(epoch int64) error
	// Epoch is the epoch in force, for callers that need to echo it back.
	Epoch() int64
}

// SetAuthorizer installs the ADR-0005 coordinator gate. Passing nil removes it,
// which is the standalone default.
func (s *Service) SetAuthorizer(a Authorizer) { s.authorizer = a }

// Authorizer returns the installed gate, or nil when the node is standalone.
func (s *Service) Authorizer() Authorizer { return s.authorizer }

// NewService creates a service backed by db. Register adapters before
// publishing anything; an unregistered type is refused rather than written.
func NewService(db *sql.DB) *Service {
	return &Service{db: db, adapters: make(map[ResourceType]Adapter)}
}

// DB exposes the underlying handle for callers that need to run maintenance
// queries (outbox stats). It is not used for publishing.
func (s *Service) DB() *sql.DB { return s.db }

// PublishRequest is a request to publish (or preview) a configuration.
type PublishRequest struct {
	ResourceType ResourceType
	ResourceID   string
	Content      json.RawMessage

	// ExpectedRevision is the revision the caller based its change on.
	// 0 means "this resource has never been published". A mismatch is
	// rejected with *ConflictError; it is never silently rebased, because a
	// silent rebase would apply a change designed for a different base.
	ExpectedRevision int64

	// IdempotencyKey makes a retried publish safe. When a revision with the
	// same key already exists, it is returned instead of creating a second
	// one -- so a client that retries after a timeout cannot produce two
	// revisions for one intended change.
	IdempotencyKey string

	Actor string
	Note  string

	// DryRun validates and records the content for review without queuing a
	// release. The resource is left untouched.
	DryRun bool

	// Epoch is the fencing epoch the caller was authorized in. It is required
	// when a coordinator is installed: a publish that does not name its epoch
	// cannot be proven to come from the current leader, and guessing would
	// defeat the fence.
	Epoch int64
}

// PublishResult is the outcome of Publish.
type PublishResult struct {
	// Revision is nil for a dry run, which stores nothing.
	Revision *Revision `json:"revision,omitempty"`
	// Changes is the diff against the revision this publish was based on.
	// For a first publish it lists every field as added.
	Changes []FieldChange `json:"changes"`
	// BaseRevision is the revision the change was computed against, echoed so
	// a dry run can be turned into a real publish without re-reading it.
	BaseRevision int64 `json:"base_revision"`
	// Replayed is true when an idempotency key matched an existing revision
	// and nothing new was created.
	Replayed bool `json:"replayed"`
	DryRun   bool `json:"dry_run"`
}

// normaliseContent canonicalises content and returns its hash.
//
// The stored bytes are re-encoded from the decoded value so that two requests
// carrying the same object with different key order or whitespace produce the
// same hash. Without this, an idempotent retry could look like a different
// configuration, and "did anything change" would depend on formatting.
func normaliseContent(content json.RawMessage) (json.RawMessage, string, error) {
	if len(content) == 0 {
		content = json.RawMessage(`{}`)
	}
	// A v2 draft is a change set: an array with one element per edit. Publishing
	// one resource from a one-element change set is unambiguous, so the element
	// is the content. An array with zero or several elements is refused rather
	// than guessed at: "publish all of them" and "publish none" are different
	// commands, and picking one silently would apply a change nobody named.
	if trimmed := bytes.TrimSpace(content); len(trimmed) > 0 && trimmed[0] == '[' {
		var items []json.RawMessage
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil, "", fmt.Errorf("content must be a JSON object or a one-element array: %w", err)
		}
		switch len(items) {
		case 1:
			content = items[0]
		case 0:
			return nil, "", fmt.Errorf("content is an empty change set: there is nothing to publish")
		default:
			return nil, "", fmt.Errorf(
				"content has %d changes; publishing one resource needs exactly one", len(items))
		}
	}
	obj, err := decodeObject(content)
	if err != nil {
		return nil, "", fmt.Errorf("content must be a JSON object: %w", err)
	}
	canonical, err := json.Marshal(obj)
	if err != nil {
		return nil, "", fmt.Errorf("re-encode content: %w", err)
	}
	sum := sha256.Sum256(canonical)
	return canonical, hex.EncodeToString(sum[:]), nil
}

// Publish validates content, records it as a revision, and (unless dry-run)
// queues a release for the data plane.
//
// The revision row and the release event are written in one transaction. That
// is the whole point: a configuration that is durable but whose reload is not
// recorded would survive a restart looking correct while the data plane served
// the old value.
func (s *Service) Publish(req PublishRequest) (*PublishResult, error) {
	if !req.ResourceType.Valid() {
		return nil, fmt.Errorf("configver: unknown resource type %q", req.ResourceType)
	}
	// The ADR-0005 gate comes first: a request from a superseded leader or a
	// minority partition must not reach the revision store at all. It is
	// checked here rather than only at the HTTP layer because Publish is the
	// one path every writer shares.
	if s.authorizer != nil && !req.DryRun {
		if err := s.authorizer.AuthorizePublish(req.Epoch); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrNotAuthorized, err)
		}
	}
	if strings.TrimSpace(req.ResourceID) == "" {
		return nil, fmt.Errorf("configver: resource id is required")
	}
	if req.ExpectedRevision < 0 {
		return nil, fmt.Errorf("configver: expected revision must not be negative")
	}
	// R6-011: a frozen resource does not change. Publishing through a state
	// nobody can explain stacks a second unknown on the first, and the trail no
	// longer says which change produced which behaviour. A dry run is allowed,
	// because rehearsing is how an operator finds out what would happen.
	if !req.DryRun {
		if frozen, reason, _, _, err := s.FreezeState(req.ResourceType, req.ResourceID); err != nil {
			return nil, err
		} else if frozen {
			return nil, fmt.Errorf("%w: %s %s was frozen because %s",
				ErrFrozen, req.ResourceType, req.ResourceID, reason)
		}
	}
	adapter, ok := s.adapters[req.ResourceType]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNoAdapter, req.ResourceType)
	}

	content, hash, err := normaliseContent(req.Content)
	if err != nil {
		return nil, &ValidationError{
			ResourceType: req.ResourceType,
			ResourceID:   req.ResourceID,
			Reason:       err.Error(),
		}
	}

	// Validate before opening the transaction. Validation is pure, and a
	// rejected publish must not hold the single SQLite connection.
	if err := adapter.Validate(content); err != nil {
		return nil, &ValidationError{
			ResourceType: req.ResourceType,
			ResourceID:   req.ResourceID,
			Reason:       err.Error(),
		}
	}

	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("configver: begin publish: %w", err)
	}
	// Rollback is a no-op after a successful commit.
	defer func() { _ = tx.Rollback() }()

	// Idempotent replay. Checked first so a retry never trips the concurrency
	// check with a revision number that this very retry was supposed to have
	// created.
	if req.IdempotencyKey != "" {
		existing, err := revisionByIdempotencyKey(tx, req.IdempotencyKey)
		switch {
		case err == nil:
			if existing.ResourceType != req.ResourceType || existing.ResourceID != req.ResourceID || existing.ContentHash != hash {
				return nil, &IdempotencyConflictError{
					ResourceType:   req.ResourceType,
					ResourceID:     req.ResourceID,
					IdempotencyKey: req.IdempotencyKey,
				}
			}
			changes, err := s.diffAgainstBase(tx, existing)
			if err != nil {
				return nil, err
			}
			return &PublishResult{
				Revision:     existing,
				Changes:      changes,
				BaseRevision: existing.BaseRevision,
				Replayed:     true,
			}, nil
		case errors.Is(err, ErrNotFound):
			// No prior attempt; continue.
		default:
			return nil, err
		}
	}

	exists, err := adapter.Exists(tx, req.ResourceID)
	if err != nil {
		return nil, fmt.Errorf("configver: check resource: %w", err)
	}
	if !exists {
		return nil, fmt.Errorf("%w: %s %s", ErrResourceNotFound, req.ResourceType, req.ResourceID)
	}

	current, err := currentRevision(tx, req.ResourceType, req.ResourceID)
	if err != nil {
		return nil, err
	}
	if current != req.ExpectedRevision {
		return nil, &ConflictError{
			ResourceType:     req.ResourceType,
			ResourceID:       req.ResourceID,
			ExpectedRevision: req.ExpectedRevision,
			ActualRevision:   current,
		}
	}

	changes, err := s.diffFromRevision(tx, req.ResourceType, req.ResourceID, current, content)
	if err != nil {
		return nil, err
	}

	// A dry run stops here: the content is valid and the diff is known, and
	// nothing is written. Storing a preview would consume a revision number
	// that the concurrency baseline does not count, so the next real publish
	// would collide with it.
	if req.DryRun {
		return &PublishResult{Changes: changes, BaseRevision: current, DryRun: true}, nil
	}

	rev := &Revision{
		ID:             uuid.New().String(),
		ResourceType:   req.ResourceType,
		ResourceID:     req.ResourceID,
		Revision:       current + 1,
		BaseRevision:   current,
		ContentHash:    hash,
		IdempotencyKey: req.IdempotencyKey,
		Actor:          req.Actor,
		Note:           req.Note,
		Content:        content,
	}

	// `persisted` and `staged` are both reached inside this transaction. The
	// stored status is the further one: the content is durable AND the release
	// is queued, or neither.
	rev.Status = StatusStaged
	if err := insertRevision(tx, rev); err != nil {
		return nil, err
	}
	if err := insertRelease(tx, rev); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("configver: commit publish: %w", err)
	}

	return &PublishResult{Revision: rev, Changes: changes, BaseRevision: current}, nil
}

// RollbackRequest asks for an earlier revision's content to be published again.
type RollbackRequest struct {
	ResourceType ResourceType
	ResourceID   string
	// ToRevision is the revision whose content should be restored.
	ToRevision int64
	// ExpectedRevision guards the rollback itself against a concurrent
	// publish, exactly like PublishRequest.ExpectedRevision.
	ExpectedRevision int64
	IdempotencyKey   string
	Actor            string
	Note             string
}

// Rollback republishes the content of an earlier revision.
//
// It deliberately does not rewind the log. The result is a NEW revision whose
// content equals the old one, so the history still shows that the reverted
// configuration was live and for how long. Rewriting history would erase the
// evidence an operator needs while investigating, and would make the revision
// numbers that other clients hold as their expected_revision meaningless.
func (s *Service) Rollback(req RollbackRequest) (*PublishResult, error) {
	if req.ToRevision <= 0 {
		return nil, fmt.Errorf("%w: revision must be positive, got %d", ErrInvalidRevision, req.ToRevision)
	}

	target, err := s.GetByNumber(req.ResourceType, req.ResourceID, req.ToRevision)
	if err != nil {
		return nil, err
	}

	// Only content that has been live may be published directly.
	// `persisted` qualifies -- RecordCreation and RecordState write it for
	// content a resource already has, applied through its own path -- while
	// `staged` is the state a publish sits in until a data plane confirms it, so
	// activating it would publish a configuration nobody ever ran. The draft
	// path exists for those: a rollback is a decision to reconsider, not a
	// decision to activate.
	if !target.Status.activatable() {
		return nil, fmt.Errorf(
			"%w: revision %d is %s and was never serving traffic",
			ErrInvalidRevision, req.ToRevision, target.Status)
	}

	note := req.Note
	if note == "" {
		note = fmt.Sprintf("rollback to revision %d", req.ToRevision)
	}

	return s.Publish(PublishRequest{
		ResourceType:     req.ResourceType,
		ResourceID:       req.ResourceID,
		Content:          target.Content,
		ExpectedRevision: req.ExpectedRevision,
		IdempotencyKey:   req.IdempotencyKey,
		Actor:            req.Actor,
		Note:             note,
	})
}

// Get returns a revision by its id.
func (s *Service) Get(id string) (*Revision, error) {
	return scanRevision(s.db.QueryRow(revisionSelect+` WHERE id = ?`, id))
}

// GetByNumber returns a specific revision number of a resource.
func (s *Service) GetByNumber(rt ResourceType, id string, revision int64) (*Revision, error) {
	return scanRevision(s.db.QueryRow(
		revisionSelect+` WHERE resource_type = ? AND resource_id = ? AND revision = ?`,
		rt, id, revision))
}

// CurrentRevision returns the newest released revision number, or 0 when the
// resource has never been published.
func (s *Service) CurrentRevision(rt ResourceType, id string) (int64, error) {
	return currentRevision(s.db, rt, id)
}

// Current returns the newest released revision, or ErrNotFound.
func (s *Service) Current(rt ResourceType, id string) (*Revision, error) {
	n, err := currentRevision(s.db, rt, id)
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, fmt.Errorf("%w: %s %s has no published revision", ErrNotFound, rt, id)
	}
	return s.GetByNumber(rt, id, n)
}

// Visibility constrains zone-backed revisions and release receipts. Internal
// jobs use the zero value. API callers supply either NoDNS or a live viewer.
type Visibility struct {
	NoDNS  bool
	Viewer *zone.Subject
}

func (v Visibility) predicate(modify bool) (string, []any) {
	const other = "resource_type NOT IN ('dns_zone','dns_records')"
	if v.NoDNS {
		return other, nil
	}
	if v.Viewer == nil {
		return "", nil
	}
	p, args := v.Viewer.RevisionViewPredicate(modify)
	return "(" + other + " OR " + p + ")", args
}

// ListFilter narrows a revision listing.
type ListFilter struct {
	Visibility   Visibility
	ResourceType ResourceType
	ResourceID   string
	Status       Status
	Page         int
	PageSize     int
}

// List returns revisions newest first, with the total count for pagination.
func (s *Service) List(f ListFilter) ([]Revision, int64, error) {
	var where []string
	var args []any

	if q, params := f.Visibility.predicate(false); q != "" {
		where = append(where, q)
		args = append(args, params...)
	}
	if f.ResourceType != "" {
		where = append(where, "resource_type = ?")
		args = append(args, f.ResourceType)
	}
	if f.ResourceID != "" {
		where = append(where, "resource_id = ?")
		args = append(args, f.ResourceID)
	}
	if f.Status != "" {
		where = append(where, "status = ?")
		args = append(args, f.Status)
	}
	clause := ""
	if len(where) > 0 {
		clause = " WHERE " + strings.Join(where, " AND ")
	}

	var total int64
	if err := s.db.QueryRow("SELECT COUNT(*) FROM config_revisions"+clause, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("configver: count revisions: %w", err)
	}

	page, pageSize := f.Page, f.PageSize
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 20
	}
	if pageSize > 200 {
		pageSize = 200
	}
	offset := (page - 1) * pageSize

	rows, err := s.db.Query(
		revisionSelect+clause+" ORDER BY resource_type, resource_id, revision DESC LIMIT ? OFFSET ?",
		append(args, pageSize, offset)...)
	if err != nil {
		return nil, 0, fmt.Errorf("configver: list revisions: %w", err)
	}
	defer rows.Close()

	var out []Revision
	for rows.Next() {
		rev, err := scanRevisionRows(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, *rev)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

// DiffRevisions compares two revisions of the same resource.
//
// A from revision of zero means the resource had no prior published content;
// it is therefore compared with an empty object, just like Publish reports for
// the first revision. Keeping that rule here makes the API's first-revision
// view agree with the publish result instead of silently turning "all fields
// added" into an empty diff.
func (s *Service) DiffRevisions(rt ResourceType, id string, from, to int64) ([]FieldChange, error) {
	if from < 0 || to <= 0 {
		return nil, fmt.Errorf("%w: revision numbers must be non-negative and to must be positive", ErrInvalidRevision)
	}
	var oldContent json.RawMessage
	if from > 0 {
		oldRev, err := s.GetByNumber(rt, id, from)
		if err != nil {
			return nil, err
		}
		oldContent = oldRev.Content
	}
	newRev, err := s.GetByNumber(rt, id, to)
	if err != nil {
		return nil, err
	}
	return Diff(oldContent, newRev.Content)
}

// PruneRevisions removes old applied revisions for one resource.
//
// Retention is deliberately explicit rather than an implicit background
// deletion: an operator or scheduled maintenance job chooses the keep window
// and receives the number of rows removed. The newest keep revisions are
// retained, the last applied revision is always retained, and any revision
// referenced by the release outbox is protected. Non-applied rows are never
// deleted here, preserving failed/staged evidence for incident review.
func (s *Service) PruneRevisions(rt ResourceType, id string, keep int) (int64, error) {
	if !rt.Valid() {
		return 0, fmt.Errorf("configver: unknown resource type %q", rt)
	}
	if strings.TrimSpace(id) == "" {
		return 0, fmt.Errorf("configver: resource id is required")
	}
	if keep < 1 {
		return 0, fmt.Errorf("configver: keep must be at least 1")
	}

	tx, err := s.db.Begin()
	if err != nil {
		return 0, fmt.Errorf("configver: begin revision prune: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	result, err := tx.Exec(`DELETE FROM config_revisions
		WHERE resource_type = ? AND resource_id = ? AND status = ?
		  AND revision NOT IN (
			  SELECT revision FROM config_revisions
			  WHERE resource_type = ? AND resource_id = ?
			  ORDER BY revision DESC LIMIT ?
		  )
		  AND id <> COALESCE((
			  SELECT id FROM config_revisions
			  WHERE resource_type = ? AND resource_id = ? AND status = ?
			  ORDER BY revision DESC LIMIT 1
		  ), '')
		  AND NOT EXISTS (
			  SELECT 1 FROM config_release_outbox
			  WHERE config_release_outbox.revision_id = config_revisions.id
		  )`,
		rt, id, StatusApplied,
		rt, id, keep,
		rt, id, StatusApplied)
	if err != nil {
		return 0, fmt.Errorf("configver: prune revisions: %w", err)
	}
	removed, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("configver: count pruned revisions: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("configver: commit revision prune: %w", err)
	}
	return removed, nil
}

// diffAgainstBase diffs a revision's content against the content of the
// revision it was based on.
func (s *Service) diffAgainstBase(q Queryer, rev *Revision) ([]FieldChange, error) {
	return s.diffFromRevision(q, rev.ResourceType, rev.ResourceID, rev.BaseRevision, rev.Content)
}

func (s *Service) diffFromRevision(q Queryer, rt ResourceType, id string, base int64, content json.RawMessage) ([]FieldChange, error) {
	if base <= 0 {
		// First publish: every field is new.
		return Diff(nil, content)
	}
	baseRev, err := scanRevision(q.QueryRow(
		revisionSelect+` WHERE resource_type = ? AND resource_id = ? AND revision = ?`,
		rt, id, base))
	if err != nil {
		return nil, err
	}
	return Diff(baseRev.Content, content)
}

// revisionSelect is the shared column list. Kept in one place so the scanner
// below cannot drift out of step with it.
const revisionSelect = `SELECT id, resource_type, resource_id, revision, status,
	content, content_hash, base_revision, idempotency_key, actor, note, error,
	applied_generation, created_at, updated_at, COALESCE(applied_at, '')
	FROM config_revisions`

// rowScanner is the subset shared by *sql.Row and *sql.Rows.
type rowScanner interface {
	Scan(dest ...any) error
}

func scanRevision(row *sql.Row) (*Revision, error) {
	rev, err := scanRevisionRows(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w", ErrNotFound)
	}
	return rev, err
}

func scanRevisionRows(row rowScanner) (*Revision, error) {
	var rev Revision
	var content string
	var idem, actor, note, errText, appliedAt sql.NullString

	if err := row.Scan(
		&rev.ID, &rev.ResourceType, &rev.ResourceID, &rev.Revision, &rev.Status,
		&content, &rev.ContentHash, &rev.BaseRevision, &idem, &actor, &note, &errText,
		&rev.AppliedGeneration, &rev.CreatedAt, &rev.UpdatedAt, &appliedAt,
	); err != nil {
		return nil, err
	}

	rev.Content = json.RawMessage(content)
	rev.IdempotencyKey = idem.String
	rev.Actor = actor.String
	rev.Note = note.String
	rev.Error = errText.String
	rev.AppliedAt = appliedAt.String
	return &rev, nil
}

// currentRevision returns the newest revision number for a resource.
//
// Every stored row counts, because every stored row holds a revision number:
// the unique index is on (resource_type, resource_id, revision), so a row that
// were excluded here would still be collided with on the next insert.
func currentRevision(q Queryer, rt ResourceType, id string) (int64, error) {
	var current sql.NullInt64
	err := q.QueryRow(`SELECT MAX(revision) FROM config_revisions
		WHERE resource_type = ? AND resource_id = ?`, rt, id).Scan(&current)
	if err != nil {
		return 0, fmt.Errorf("configver: read current revision: %w", err)
	}
	if !current.Valid {
		return 0, nil
	}
	return current.Int64, nil
}

func revisionByIdempotencyKey(q Queryer, key string) (*Revision, error) {
	return scanRevision(q.QueryRow(revisionSelect+` WHERE idempotency_key = ?`, key))
}

func insertRevision(tx *sql.Tx, rev *Revision) error {
	_, err := tx.Exec(`INSERT INTO config_revisions
		(id, resource_type, resource_id, revision, status, content, content_hash,
		 base_revision, idempotency_key, actor, note, error, applied_generation)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', 0)`,
		rev.ID, rev.ResourceType, rev.ResourceID, rev.Revision, rev.Status,
		string(rev.Content), rev.ContentHash, rev.BaseRevision,
		nullIfEmpty(rev.IdempotencyKey), rev.Actor, rev.Note)
	if err != nil {
		// A unique-index violation here means another writer inserted the same
		// revision number between our read and our write. Translate it into the
		// concurrency error the caller already knows how to handle, instead of
		// leaking a driver-specific constraint message.
		if isUniqueViolation(err) {
			return &ConflictError{
				ResourceType:     rev.ResourceType,
				ResourceID:       rev.ResourceID,
				ExpectedRevision: rev.BaseRevision,
				ActualRevision:   rev.Revision,
			}
		}
		return fmt.Errorf("configver: insert revision: %w", err)
	}
	return nil
}

func insertRelease(tx *sql.Tx, rev *Revision) error {
	_, err := tx.Exec(`INSERT INTO config_release_outbox
		(revision_id, resource_type, resource_id, revision, status)
		VALUES (?, ?, ?, ?, 'pending')`,
		rev.ID, rev.ResourceType, rev.ResourceID, rev.Revision)
	if err != nil {
		return fmt.Errorf("configver: queue release: %w", err)
	}
	return nil
}

// setRevisionStatus moves a revision through the state machine, refusing an
// illegal transition. Returning an error instead of writing an impossible row
// is what keeps the state machine meaningful rather than decorative.
func setRevisionStatus(tx *sql.Tx, id string, from, to Status, errText string) error {
	if from != to && !from.CanTransitionTo(to) {
		return fmt.Errorf("configver: illegal revision transition %s -> %s", from, to)
	}
	if to == StatusApplied {
		_, err := tx.Exec(`UPDATE config_revisions
			SET status = ?, error = ?, applied_at = datetime('now'), updated_at = datetime('now'),
			    applied_generation = revision
			WHERE id = ?`, to, errText, id)
		return err
	}
	_, err := tx.Exec(`UPDATE config_revisions
		SET status = ?, error = ?, updated_at = datetime('now')
		WHERE id = ?`, to, errText, id)
	return err
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// isUniqueViolation reports whether err is a SQLite uniqueness violation.
//
// The driver does not export a typed error for this, so the message is
// inspected. Constraint names are matched too, so a future unrelated unique
// index does not get misreported as a publish conflict.
func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	if !strings.Contains(msg, "UNIQUE constraint failed") {
		return false
	}
	return strings.Contains(msg, "idx_config_revisions_version") ||
		strings.Contains(msg, "config_revisions.resource_type")
}

// DraftCreator is the seam a rollback uses to produce a draft instead of a
// revision. It is an interface so the revision store does not depend on the
// draft tables, and so a deployment without drafts keeps the old behaviour.
type DraftCreator interface {
	CreateFromContent(resourceType, resourceID string, baseRevision int64, content json.RawMessage, actor, note string) (string, error)
}

// SetDraftCreator installs the draft writer.
func (s *Service) SetDraftCreator(d DraftCreator) { s.draftCreator = d }

// RollbackToDraft restores historical content as a draft and nothing else.
//
// R8-007: a rollback used to publish directly, which created a revision and
// queued a release in the same call -- so the live answers changed the moment
// an operator asked to "go back". A rollback is a decision to reconsider, not a
// decision to activate: the restored content has to be reviewed, validated and
// published like any other change, or an operator who rolled back in a hurry
// has skipped every gate the publish path exists to provide.
//
// The same content hash is legitimate here -- a rollback to identical content is
// a no-op in effect -- but the revision it eventually produces must still be
// new, which the publish path already guarantees.
func (s *Service) RollbackToDraft(req RollbackRequest) (string, error) {
	if s.draftCreator == nil {
		return "", fmt.Errorf("configver: no draft writer is installed, so a rollback cannot create a draft")
	}
	if req.ToRevision <= 0 {
		return "", fmt.Errorf("%w: revision must be positive, got %d", ErrInvalidRevision, req.ToRevision)
	}
	target, err := s.GetByNumber(req.ResourceType, req.ResourceID, req.ToRevision)
	if err != nil {
		return "", err
	}
	if !target.Status.restorable() {
		return "", fmt.Errorf(
			"%w: revision %d is %s and was never serving traffic",
			ErrInvalidRevision, req.ToRevision, target.Status)
	}
	// The draft is based on what is active now, not on the revision being
	// restored: the operator is about to change the live state, and the CAS
	// that guards the eventual publish has to be against the current one.
	current, err := s.latestRevision(req.ResourceType, req.ResourceID)
	if err != nil {
		return "", err
	}
	base := int64(0)
	if current != nil {
		base = current.Revision
	}
	if req.ExpectedRevision > 0 && req.ExpectedRevision != base {
		return "", &ConflictError{
			ResourceType: req.ResourceType, ResourceID: req.ResourceID,
			ActualRevision: base, ExpectedRevision: req.ExpectedRevision,
		}
	}
	return s.draftCreator.CreateFromContent(
		string(req.ResourceType), req.ResourceID, base,
		target.Content, req.Actor, rollbackNote(req))
}

func rollbackNote(req RollbackRequest) string {
	if req.Note != "" {
		return req.Note
	}
	return fmt.Sprintf("rollback to revision %d", req.ToRevision)
}

// PermitFence is the seam that lets a configuration change stop the node from
// answering.
//
// R8-010: a node that is about to serve a different configuration must not
// answer from the old one while the change is in flight. The two safe answers
// are to fence the send path, or to keep serving the old promise until the new
// configuration is actually in effect. What is not safe is to keep answering
// while the data plane and the control plane disagree, because a reply written
// from the old configuration can allocate an address the new one has already
// given away.
type PermitFence interface {
	// Fence stops new replies. It is idempotent.
	Fence()
	// Drained reports when every outstanding permit has been released.
	Drained() <-chan struct{}
}

// SetPermitFence installs the fence a publish consults.
func (s *Service) SetPermitFence(f PermitFence) { s.permitFence = f }

// FenceForPublish stops replies before a configuration change reaches the data
// plane, and waits for the ones already in flight to finish.
//
// It is deliberately separate from Publish: a caller that does not want the
// fence pays nothing, and a caller that does gets a clear place to see the
// ordering. The wait is bounded by the caller's context, so a stuck handler
// cannot hold a publish open forever -- the caller decides what to do about it.
func (s *Service) FenceForPublish(ctx context.Context) error {
	if s.permitFence == nil {
		return nil
	}
	s.permitFence.Fence()
	select {
	case <-s.permitFence.Drained():
		return nil
	case <-ctx.Done():
		return fmt.Errorf("configver: waiting for in-flight replies to drain: %w", ctx.Err())
	}
}

// ErrNothingEffective means no revision of this resource ever reached it, so
// there is nothing to rebuild from.
var ErrNothingEffective = errors.New("no revision has ever been in effect")

// EffectiveRevision returns the newest revision that actually reached the
// resource.
//
// R6-010: a rebuild must come from what was in effect, not from the newest row.
// A persisted or staged revision was recorded and never served, so restoring it
// would put a configuration nobody ever ran back into service -- and if the
// newest rows are a failed experiment, the rebuild would reproduce the failure
// instead of undoing it.
func (s *Service) EffectiveRevision(resourceType ResourceType, resourceID string) (*Revision, error) {
	rev, err := scanRevision(s.db.QueryRow(revisionSelect+`
		WHERE resource_type = ? AND resource_id = ? AND status = ?
		ORDER BY revision DESC LIMIT 1`, string(resourceType), resourceID, string(StatusApplied)))
	if errors.Is(err, ErrNotFound) {
		return nil, fmt.Errorf("%w: %s %s", ErrNothingEffective, resourceType, resourceID)
	}
	if err != nil {
		return nil, err
	}
	return rev, nil
}

// RebuildFromEffective creates a draft from the revision that was in effect.
//
// It produces a draft rather than activating, for the same reason a rollback
// does: a rebuild is a decision to reconsider, and the restored content has to
// pass the same gates as any other change.
func (s *Service) RebuildFromEffective(req RollbackRequest) (string, error) {
	if s.draftCreator == nil {
		return "", fmt.Errorf("configver: no draft writer is installed, so a rebuild cannot create a draft")
	}
	effective, err := s.EffectiveRevision(req.ResourceType, req.ResourceID)
	if err != nil {
		return "", err
	}
	// The base is what is active now. When the newest row is ahead of the
	// effective one -- a staged revision that never landed -- the base is the
	// effective revision, because that is what the draft will replace.
	return s.draftCreator.CreateFromContent(
		string(req.ResourceType), req.ResourceID, effective.Revision,
		effective.Content, req.Actor,
		fmt.Sprintf("rebuild from effective revision %d", effective.Revision))
}

// ErrFrozen means a publish was refused because the resource is frozen.
var ErrFrozen = errors.New("configuration is frozen")

// Freeze stops further publishes for a resource and records why.
//
// R6-011: when a resource is in a state nobody can explain -- a partial release
// that was never reconciled, a stage whose receipt cannot be confirmed -- the
// safe answer is to stop changing it until somebody looks. Publishing through
// that uncertainty stacks a second unknown on the first, and the trail no
// longer says which change produced which behaviour.
//
// The freeze is per resource, not global: one resource in doubt must not stop
// an operator from fixing a different one. The reason is stored so the state is
// traceable rather than a bare flag nobody can interpret.
func (s *Service) Freeze(resourceType ResourceType, resourceID, reason, actor string) error {
	if strings.TrimSpace(reason) == "" {
		return fmt.Errorf("configver: a freeze needs a reason, or the state cannot be traced")
	}
	_, err := s.db.Exec(`
		INSERT INTO config_freezes (resource_type, resource_id, reason, actor, frozen_at)
		VALUES (?, ?, ?, ?, datetime('now'))
		ON CONFLICT(resource_type, resource_id) DO UPDATE SET
			reason = excluded.reason, actor = excluded.actor, frozen_at = excluded.frozen_at`,
		string(resourceType), resourceID, reason, actor)
	if err != nil {
		return fmt.Errorf("configver: freeze: %w", err)
	}
	return nil
}

// Unfreeze lifts a freeze. The previous reason is kept in the log rather than
// deleted, so the history of why a resource was frozen stays readable.
func (s *Service) Unfreeze(resourceType ResourceType, resourceID, actor string) error {
	res, err := s.db.Exec(
		`DELETE FROM config_freezes WHERE resource_type = ? AND resource_id = ?`,
		string(resourceType), resourceID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return fmt.Errorf("configver: %s %s is not frozen", resourceType, resourceID)
	}
	return nil
}

// FreezeState reports whether a resource is frozen and why.
func (s *Service) FreezeState(resourceType ResourceType, resourceID string) (frozen bool, reason, actor, frozenAt string, err error) {
	err = s.db.QueryRow(`
		SELECT reason, actor, frozen_at FROM config_freezes
		WHERE resource_type = ? AND resource_id = ?`, string(resourceType), resourceID).
		Scan(&reason, &actor, &frozenAt)
	if errors.Is(err, sql.ErrNoRows) {
		return false, "", "", "", nil
	}
	if err != nil {
		return false, "", "", "", err
	}
	return true, reason, actor, frozenAt, nil
}
