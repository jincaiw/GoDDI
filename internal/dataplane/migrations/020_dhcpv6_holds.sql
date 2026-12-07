-- +goose Up
-- Expand only. Existing v4 rows keep their meaning: family=4, no prefix length,
-- no DUID/IAID, no preferred expiry. Nothing here rewrites or removes a row.
-- DHCPv6 bindings live beside the v4 table rather than inside it. The HA peer
-- protocol carries every column of dhcp_leases (TestTheRowOnTheWireCarriesEveryColumn),
-- and v6 HA is a separate R3 gate (ADR-0015): adding v6 columns here would make
-- the shipped v4 protocol silently incomplete.
CREATE TABLE IF NOT EXISTS dhcp_v6_bindings (
    id            TEXT PRIMARY KEY,
    scope_id      TEXT NOT NULL,
    address       TEXT NOT NULL,
    prefix_len    INTEGER NOT NULL,
    duid          TEXT NOT NULL,
    iaid          INTEGER NOT NULL,
    ia_kind       TEXT NOT NULL CHECK(ia_kind IN ('na','pd')),
    lease_start   DATETIME NOT NULL,
    valid_end     DATETIME NOT NULL,
    preferred_end DATETIME NOT NULL,
    status        TEXT NOT NULL,
    generation    INTEGER NOT NULL DEFAULT 1
);

-- The hold model is the production half of contracts/hold-reference.sql. It is
-- additive: nothing in the v4 path reads or writes these tables yet, so an
-- older binary ignores them completely. ADR-0015 records that the v6 path must
-- not claim full hold semantics until a committing Reply writes one atomically.
CREATE TABLE IF NOT EXISTS resource_hold (
    hold_id        TEXT PRIMARY KEY,
    space_id       TEXT NOT NULL,
    family         INTEGER NOT NULL CHECK(family IN (4,6)),
    lo             BLOB NOT NULL,
    hi             BLOB NOT NULL,
    binding_id     TEXT NOT NULL,
    safe_reuse_ms  INTEGER CHECK(safe_reuse_ms >= 0),
    revision       INTEGER NOT NULL CHECK(revision >= 1),
    CHECK(length(lo) = CASE family WHEN 4 THEN 4 ELSE 16 END
          AND length(hi) = length(lo) AND lo <= hi)
) STRICT;

CREATE INDEX IF NOT EXISTS hold_range ON resource_hold(space_id, family, lo, hi);

-- Any overlap in the same space and family is refused. For IA_PD the caller
-- passes the whole delegated prefix as lo/hi, so any intersection is caught.
-- +goose StatementBegin
CREATE TRIGGER IF NOT EXISTS hold_insert_guard BEFORE INSERT ON resource_hold
WHEN EXISTS(SELECT 1 FROM resource_hold h
            WHERE h.space_id=NEW.space_id AND h.family=NEW.family
              AND h.lo<=NEW.hi AND h.hi>=NEW.lo)
BEGIN SELECT RAISE(ABORT, 'RESOURCE_OVERLAP'); END;
-- +goose StatementEnd

-- A hold can only be extended, never shortened or re-pointed at another
-- binding. A clock jump must not take time away from a promise already made.
-- +goose StatementBegin
CREATE TRIGGER IF NOT EXISTS hold_update_guard BEFORE UPDATE ON resource_hold
WHEN NEW.hold_id<>OLD.hold_id OR NEW.space_id<>OLD.space_id
  OR NEW.family<>OLD.family OR NEW.lo<>OLD.lo OR NEW.hi<>OLD.hi
  OR NEW.binding_id<>OLD.binding_id OR NEW.revision<>OLD.revision+1
  OR (OLD.safe_reuse_ms IS NULL AND NEW.safe_reuse_ms IS NOT NULL)
  OR (OLD.safe_reuse_ms IS NOT NULL AND NEW.safe_reuse_ms IS NOT NULL
      AND NEW.safe_reuse_ms<OLD.safe_reuse_ms)
BEGIN SELECT RAISE(ABORT, 'HOLD_SHRINK_OR_IDENTITY_CHANGE'); END;
-- +goose StatementEnd

CREATE TABLE IF NOT EXISTS hold_release_audit (
    hold_id        TEXT PRIMARY KEY,
    revision       INTEGER NOT NULL,
    reason         TEXT NOT NULL CHECK(reason IN ('trusted_expiry','independent_verified_evidence')),
    evidence_hash  BLOB NOT NULL CHECK(length(evidence_hash) = 32),
    verified_at_ms INTEGER NOT NULL CHECK(verified_at_ms >= 0)
) STRICT;

-- Releasing a hold requires proof matching the current revision. An unknown or
-- shorter-than-safe-reuse time cannot release it.
-- +goose StatementBegin
CREATE TRIGGER IF NOT EXISTS hold_delete_guard BEFORE DELETE ON resource_hold
WHEN NOT EXISTS(SELECT 1 FROM hold_release_audit a
                WHERE a.hold_id=OLD.hold_id AND a.revision=OLD.revision
                  AND (a.reason='independent_verified_evidence'
                       OR (OLD.safe_reuse_ms IS NOT NULL
                           AND a.verified_at_ms>=OLD.safe_reuse_ms)))
BEGIN SELECT RAISE(ABORT, 'UNPROVEN_RELEASE'); END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER IF NOT EXISTS hold_release_validate BEFORE INSERT ON hold_release_audit
WHEN EXISTS(SELECT 1 FROM hold_release_audit a WHERE a.hold_id=NEW.hold_id)
  OR NOT EXISTS(SELECT 1 FROM resource_hold h
                WHERE h.hold_id=NEW.hold_id AND h.revision=NEW.revision
                  AND (NEW.reason='independent_verified_evidence'
                       OR (h.safe_reuse_ms IS NOT NULL
                           AND NEW.verified_at_ms>=h.safe_reuse_ms)))
BEGIN SELECT RAISE(ABORT, 'INVALID_RELEASE_PROOF'); END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER IF NOT EXISTS hold_release_no_update BEFORE UPDATE ON hold_release_audit
BEGIN SELECT RAISE(ABORT, 'IMMUTABLE_RELEASE_AUDIT'); END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER IF NOT EXISTS hold_release_no_delete BEFORE DELETE ON hold_release_audit
BEGIN SELECT RAISE(ABORT, 'IMMUTABLE_RELEASE_AUDIT'); END;
-- +goose StatementEnd

-- Inserting valid proof releases the hold in the same transaction.
-- +goose StatementBegin
CREATE TRIGGER IF NOT EXISTS hold_release_atomic AFTER INSERT ON hold_release_audit
BEGIN
    DELETE FROM resource_hold WHERE hold_id=NEW.hold_id AND revision=NEW.revision;
    SELECT CASE WHEN changes()<>1 THEN RAISE(ABORT, 'RELEASE_CAS_FAILED') END;
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER IF NOT EXISTS hold_no_reuse_id BEFORE INSERT ON resource_hold
WHEN EXISTS(SELECT 1 FROM hold_release_audit a WHERE a.hold_id=NEW.hold_id)
BEGIN SELECT RAISE(ABORT, 'RETIRED_HOLD_ID'); END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER IF EXISTS hold_no_reuse_id;
DROP TRIGGER IF EXISTS hold_release_atomic;
DROP TRIGGER IF EXISTS hold_release_no_delete;
DROP TRIGGER IF EXISTS hold_release_no_update;
DROP TRIGGER IF EXISTS hold_release_validate;
DROP TRIGGER IF EXISTS hold_delete_guard;
DROP TABLE IF EXISTS hold_release_audit;
DROP TRIGGER IF EXISTS hold_update_guard;
DROP TRIGGER IF EXISTS hold_insert_guard;
DROP INDEX IF EXISTS hold_range;
DROP TABLE IF EXISTS resource_hold;
DROP TABLE IF EXISTS dhcp_v6_bindings;
