package configdraft

import (
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/jincaiw/GoDDI/internal/config"
	"github.com/jincaiw/GoDDI/internal/database"
	_ "modernc.org/sqlite"
)

// The tests run against the real shipped migrations, so a draft table that only
// exists in this package would fail here.
func newDraftService(t *testing.T) *Service {
	t.Helper()
	dbh, err := database.New(config.DatabaseConfig{
		Driver: "sqlite",
		DSN:    filepath.Join(t.TempDir(), "control.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dbh.Close() })
	if err := dbh.RunMigrations(filepath.Join("..", "..", "migrations")); err != nil {
		t.Fatalf("apply shipped migrations: %v", err)
	}
	return New(dbh.DB)
}

func content(v string) json.RawMessage {
	return json.RawMessage(`{"schema":1,"value":"` + v + `"}`)
}

// R8-001: a draft must never be visible as the live configuration, and one
// operator's in-progress work must not be reachable without its id.
func TestADraftIsNotVisibleAsTheLiveConfiguration(t *testing.T) {
	s := newDraftService(t)
	d, err := s.Create("dns_zone", "zone-1", 7, content("first"), "alice")
	if err != nil {
		t.Fatal(err)
	}
	if d.BaseRevision != 7 || d.Version != 1 {
		t.Fatalf("draft = %+v, want base 7 version 1", d)
	}
	// The ETag names the draft and the version together, so a token cannot be
	// replayed against a different draft or a later version.
	// The quotes are part of the token per the v2 contract's ETag pattern;
	// a client that echoes this value into X-Draft-If-Match must be accepted.
	if got := d.ETag(); got != `"d:`+d.ID+`:1"` {
		t.Fatalf("etag = %q", got)
	}

	// Reading it back requires the id.
	if _, err := s.Get(d.ID); err != nil {
		t.Fatalf("the owner could not read its own draft: %v", err)
	}
	if _, err := s.Get("not-a-draft"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an unknown id err = %v, want ErrNotFound", err)
	}
	// And it lists only under its own resource.
	others, err := s.List("dns_zone", "zone-2")
	if err != nil {
		t.Fatal(err)
	}
	if len(others) != 0 {
		t.Fatalf("a draft leaked into another resource: %+v", others)
	}
}

// R8-003: two writers that read the same version must not both succeed, and the
// version must advance exactly once.
func TestOnlyOneOfTwoConcurrentWritersWins(t *testing.T) {
	s := newDraftService(t)
	d, err := s.Create("dns_zone", "zone-1", 7, content("base"), "alice")
	if err != nil {
		t.Fatal(err)
	}

	first, err := s.Update(d.ID, 1, content("alice"), "alice")
	if err != nil {
		t.Fatalf("the first writer was refused: %v", err)
	}
	if first.Version != 2 {
		t.Fatalf("version = %d, want 2", first.Version)
	}

	// The second writer read version 1 and must now be refused rather than
	// silently rebased onto version 2.
	if _, err := s.Update(d.ID, 1, content("bob"), "bob"); !errors.Is(err, ErrVersionMismatch) {
		t.Fatalf("second writer err = %v, want ErrVersionMismatch", err)
	}
	// The refused write left the draft exactly as the winner left it.
	after, err := s.Get(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Version != 2 || after.ContentHash != first.ContentHash {
		t.Fatalf("a refused write changed the draft: %+v", after)
	}
}

// R8-005: an edit invalidates the validation. Publishing a cut that was
// validated before it changed would apply a verdict to content it never saw.
func TestAnEditInvalidatesTheValidation(t *testing.T) {
	s := newDraftService(t)
	d, _ := s.Create("dns_zone", "zone-1", 7, content("v1"), "alice")
	v, err := s.Validate(d.ID, true, "", "alice")
	if err != nil {
		t.Fatal(err)
	}

	// The validation describes version 1; publishing version 1 still works.
	if _, err := s.PublishCheck(d.ID, 1, v.ID, d.ContentHash, 7, time.Now().UTC()); err != nil {
		t.Fatalf("a valid cut was refused: %v", err)
	}

	edited, err := s.Update(d.ID, 1, content("v2"), "alice")
	if err != nil {
		t.Fatal(err)
	}
	// The old validation now describes a cut that no longer exists.
	if _, err := s.PublishCheck(d.ID, edited.Version, v.ID, edited.ContentHash, 7, time.Now().UTC()); !errors.Is(err, ErrValidationRequired) {
		t.Fatalf("err = %v, want ErrValidationRequired", err)
	}
	// A fresh validation on the new cut is accepted.
	v2, err := s.Validate(d.ID, true, "", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.PublishCheck(d.ID, edited.Version, v2.ID, edited.ContentHash, 7, time.Now().UTC()); err != nil {
		t.Fatalf("a re-validated cut was refused: %v", err)
	}
}

// R8-005: a validation is a statement about the world at one moment, so it
// expires. Live leases and permissions move.
func TestAnExpiredValidationIsRefused(t *testing.T) {
	s := newDraftService(t)
	d, _ := s.Create("dns_zone", "zone-1", 7, content("v1"), "alice")
	v, err := s.Validate(d.ID, true, "", "alice")
	if err != nil {
		t.Fatal(err)
	}
	future := time.Now().UTC().Add(s.ValidationWindow + time.Minute)
	if _, err := s.PublishCheck(d.ID, 1, v.ID, d.ContentHash, 7, future); !errors.Is(err, ErrValidationExpired) {
		t.Fatalf("err = %v, want ErrValidationExpired", err)
	}
}

// R8-006: a draft whose base has moved must not be published. The change was
// designed for a state that is no longer active, and a silent rebase would
// apply it to something the operator never saw.
func TestADraftWhoseBaseMovedIsRefused(t *testing.T) {
	s := newDraftService(t)
	d, _ := s.Create("dns_zone", "zone-1", 7, content("v1"), "alice")
	v, _ := s.Validate(d.ID, true, "", "alice")

	if _, err := s.PublishCheck(d.ID, 1, v.ID, d.ContentHash, 8, time.Now().UTC()); !errors.Is(err, ErrBaseMoved) {
		t.Fatalf("err = %v, want ErrBaseMoved", err)
	}
	// Against the base it was started from it is fine.
	if _, err := s.PublishCheck(d.ID, 1, v.ID, d.ContentHash, 7, time.Now().UTC()); err != nil {
		t.Fatalf("the draft was refused against its own base: %v", err)
	}
}

// R8-004: a content hash that does not describe the cut is refused, so a
// publish cannot name one cut and apply another.
func TestAContentHashMismatchIsRefused(t *testing.T) {
	s := newDraftService(t)
	d, _ := s.Create("dns_zone", "zone-1", 7, content("v1"), "alice")
	v, _ := s.Validate(d.ID, true, "", "alice")

	if _, err := s.PublishCheck(d.ID, 1, v.ID, "deadbeef", 7, time.Now().UTC()); !errors.Is(err, ErrContentMismatch) {
		t.Fatalf("err = %v, want ErrContentMismatch", err)
	}
}

// A validation that reported errors must not let the cut through.
func TestAFailedValidationDoesNotLetTheCutThrough(t *testing.T) {
	s := newDraftService(t)
	d, _ := s.Create("dns_zone", "zone-1", 7, content("v1"), "alice")
	v, err := s.Validate(d.ID, false, "record conflicts with an existing CNAME", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.PublishCheck(d.ID, 1, v.ID, d.ContentHash, 7, time.Now().UTC()); !errors.Is(err, ErrValidationRequired) {
		t.Fatalf("err = %v, want ErrValidationRequired", err)
	}
}

// The same content always hashes the same way, whatever order its keys were
// written in, so a retry cannot look like a different change.
func TestContentHashingIsOrderIndependent(t *testing.T) {
	a, err := HashContent(json.RawMessage(`{"a":1,"b":2}`))
	if err != nil {
		t.Fatal(err)
	}
	b, err := HashContent(json.RawMessage(`{"b":2,"a":1}`))
	if err != nil {
		t.Fatal(err)
	}
	if a != b {
		t.Fatalf("hashes differ for the same content: %s vs %s", a, b)
	}
	if _, err := HashContent(json.RawMessage(`not json`)); err == nil {
		t.Fatal("non-JSON content was hashed")
	}
}

// Discarding a draft removes it and its validations.
func TestDiscardingADraftRemovesItsValidations(t *testing.T) {
	s := newDraftService(t)
	d, _ := s.Create("dns_zone", "zone-1", 7, content("v1"), "alice")
	if _, err := s.Validate(d.ID, true, "", "alice"); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(d.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(d.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
	if err := s.Delete(d.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second delete err = %v, want ErrNotFound", err)
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM config_draft_validations WHERE draft_id = ?`, d.ID).Scan(&n); err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("validations survived the draft: %d", n)
	}
}
