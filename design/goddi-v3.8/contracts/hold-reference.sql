-- Empty reference database only. The authority writer owns all changes; not a migration.
PRAGMA foreign_keys=ON;
PRAGMA recursive_triggers=ON;
CREATE TABLE resource_hold (
 hold_id TEXT PRIMARY KEY, space_id TEXT NOT NULL, family INTEGER NOT NULL CHECK(family IN (4,6)),
 lo BLOB NOT NULL, hi BLOB NOT NULL, binding_id TEXT NOT NULL,
 safe_reuse_ms INTEGER CHECK(safe_reuse_ms>=0), -- NULL = unknown/infinite
 revision INTEGER NOT NULL CHECK(revision>=1),
 CHECK(length(lo)=CASE family WHEN 4 THEN 4 ELSE 16 END AND length(hi)=length(lo) AND lo<=hi)
) STRICT;
CREATE INDEX hold_range ON resource_hold(space_id,family,lo,hi);
CREATE TRIGGER hold_insert_guard BEFORE INSERT ON resource_hold
WHEN EXISTS(SELECT 1 FROM resource_hold h WHERE h.hold_id=NEW.hold_id) OR EXISTS(SELECT 1 FROM resource_hold h WHERE h.space_id=NEW.space_id AND h.family=NEW.family AND h.lo<=NEW.hi AND h.hi>=NEW.lo)
BEGIN SELECT RAISE(ABORT,'RESOURCE_OVERLAP'); END;
CREATE TRIGGER hold_update_guard BEFORE UPDATE ON resource_hold
WHEN NEW.hold_id<>OLD.hold_id OR NEW.space_id<>OLD.space_id OR NEW.family<>OLD.family OR NEW.lo<>OLD.lo OR NEW.hi<>OLD.hi OR NEW.binding_id<>OLD.binding_id OR NEW.revision<>OLD.revision+1 OR (OLD.safe_reuse_ms IS NULL AND NEW.safe_reuse_ms IS NOT NULL) OR (OLD.safe_reuse_ms IS NOT NULL AND NEW.safe_reuse_ms IS NOT NULL AND NEW.safe_reuse_ms<OLD.safe_reuse_ms)
BEGIN SELECT RAISE(ABORT,'HOLD_SHRINK_OR_IDENTITY_CHANGE'); END;
CREATE TABLE hold_release_audit (
 hold_id TEXT PRIMARY KEY, revision INTEGER NOT NULL, reason TEXT NOT NULL CHECK(reason IN ('trusted_expiry','independent_verified_evidence')),
 evidence_hash BLOB NOT NULL CHECK(length(evidence_hash)=32), verified_at_ms INTEGER NOT NULL CHECK(verified_at_ms>=0)
) STRICT;
CREATE TRIGGER hold_delete_guard BEFORE DELETE ON resource_hold
WHEN NOT EXISTS(SELECT 1 FROM hold_release_audit a WHERE a.hold_id=OLD.hold_id AND a.revision=OLD.revision AND (a.reason='independent_verified_evidence' OR (OLD.safe_reuse_ms IS NOT NULL AND a.verified_at_ms>=OLD.safe_reuse_ms)))
BEGIN SELECT RAISE(ABORT,'UNPROVEN_RELEASE'); END;
-- Audit proof authenticity, time trust, unique never-reused hold_id, hold conversion and transaction CAS remain service-layer invariants.
-- Reference audit rows cannot be rewritten or removed. New proof must be a fresh authorized decision.
CREATE TRIGGER hold_release_validate BEFORE INSERT ON hold_release_audit
WHEN EXISTS(SELECT 1 FROM hold_release_audit a WHERE a.hold_id=NEW.hold_id) OR NOT EXISTS(SELECT 1 FROM resource_hold h WHERE h.hold_id=NEW.hold_id AND h.revision=NEW.revision AND (NEW.reason='independent_verified_evidence' OR (h.safe_reuse_ms IS NOT NULL AND NEW.verified_at_ms>=h.safe_reuse_ms)))
BEGIN SELECT RAISE(ABORT,'INVALID_RELEASE_PROOF'); END;
CREATE TRIGGER hold_release_no_update BEFORE UPDATE ON hold_release_audit BEGIN SELECT RAISE(ABORT,'IMMUTABLE_RELEASE_AUDIT'); END;
CREATE TRIGGER hold_release_no_delete BEFORE DELETE ON hold_release_audit BEGIN SELECT RAISE(ABORT,'IMMUTABLE_RELEASE_AUDIT'); END;
CREATE TRIGGER hold_no_reuse_id BEFORE INSERT ON resource_hold WHEN EXISTS(SELECT 1 FROM hold_release_audit a WHERE a.hold_id=NEW.hold_id) BEGIN SELECT RAISE(ABORT,'RETIRED_HOLD_ID'); END;
-- Insert of verified proof releases the hold inside the same statement/transaction.
CREATE TRIGGER hold_release_atomic AFTER INSERT ON hold_release_audit
BEGIN
 DELETE FROM resource_hold WHERE hold_id=NEW.hold_id AND revision=NEW.revision;
 SELECT CASE WHEN changes()<>1 THEN RAISE(ABORT,'RELEASE_CAS_FAILED') END;
END;
-- Never expose arbitrary SQL; check evidence authenticity and time in service layer.
-- Every writer verifies recursive_triggers and foreign_keys ON. Any error rolls back the entire authority transaction.
