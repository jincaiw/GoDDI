-- +goose Up
-- R11-026/R12-007: a container is an address-space boundary, not a leaf.
-- These columns are additive; every existing subnet keeps its meaning as a
-- SUBNET with no parent. The service layer enforces strict containment,
-- acyclic parents and live-hold guards; the triggers below are the last line
-- of defence for the two facts that can be checked directly in SQL.
ALTER TABLE ipam_subnets ADD COLUMN parent_id TEXT;
ALTER TABLE ipam_subnets ADD COLUMN kind TEXT NOT NULL DEFAULT 'SUBNET';
ALTER TABLE ipam_subnets ADD COLUMN topology_revision INTEGER NOT NULL DEFAULT 1;

CREATE INDEX IF NOT EXISTS idx_ipam_subnets_parent
    ON ipam_subnets(parent_id);

-- +goose StatementBegin
CREATE TRIGGER ipam_subnets_no_self_parent BEFORE UPDATE OF parent_id, kind ON ipam_subnets
WHEN NEW.parent_id = NEW.id
BEGIN SELECT RAISE(ABORT, 'IPAM_PARENT_CYCLE'); END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER ipam_subnets_parent_must_be_container BEFORE INSERT ON ipam_subnets
WHEN NEW.parent_id IS NOT NULL AND NOT EXISTS (
    SELECT 1 FROM ipam_subnets p
    WHERE p.id = NEW.parent_id AND p.space_id = NEW.space_id
      AND p.kind = 'CONTAINER' AND p.lifecycle_state = 'active')
BEGIN SELECT RAISE(ABORT, 'IPAM_PARENT_INVALID'); END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER ipam_subnets_parent_must_be_container_update BEFORE UPDATE OF parent_id ON ipam_subnets
WHEN NEW.parent_id IS NOT NULL AND NOT EXISTS (
    SELECT 1 FROM ipam_subnets p
    WHERE p.id = NEW.parent_id AND p.space_id = NEW.space_id
      AND p.kind = 'CONTAINER' AND p.lifecycle_state = 'active')
BEGIN SELECT RAISE(ABORT, 'IPAM_PARENT_INVALID'); END;
-- +goose StatementEnd

-- A container cannot be retired while an active child still refers to it.
-- Raw DELETE was already guarded by 038; this covers the retire path.
-- +goose StatementBegin
CREATE TRIGGER ipam_subnets_retire_has_children BEFORE UPDATE OF lifecycle_state ON ipam_subnets
WHEN NEW.lifecycle_state = 'retired' AND EXISTS (
    SELECT 1 FROM ipam_subnets c
    WHERE c.parent_id = OLD.id AND c.lifecycle_state = 'active')
BEGIN SELECT RAISE(ABORT, 'IPAM_CONTAINER_HAS_ACTIVE_CHILDREN'); END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER IF EXISTS ipam_subnets_retire_has_children;
DROP TRIGGER IF EXISTS ipam_subnets_parent_must_be_container_update;
DROP TRIGGER IF EXISTS ipam_subnets_parent_must_be_container;
DROP TRIGGER IF EXISTS ipam_subnets_no_self_parent;
DROP INDEX IF EXISTS idx_ipam_subnets_parent;
ALTER TABLE ipam_subnets DROP COLUMN topology_revision;
ALTER TABLE ipam_subnets DROP COLUMN kind;
ALTER TABLE ipam_subnets DROP COLUMN parent_id;
