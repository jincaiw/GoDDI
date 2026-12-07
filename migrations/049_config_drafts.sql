-- +goose Up
-- R8-001..009: a draft is a change set the operator is still working on. It
-- must never be visible as the live configuration, so it lives in its own
-- table rather than as an unreleased revision: an unreleased revision still
-- reads as a version of the resource, and a reader could mistake it for one.
CREATE TABLE IF NOT EXISTS config_drafts (
    draft_id      TEXT PRIMARY KEY,
    resource_type TEXT NOT NULL,
    resource_id   TEXT NOT NULL,
    -- base_revision is the active revision the draft was started from. A draft
    -- may be saved against a base that has since moved, but it may never be
    -- published against one: the change was designed for a different state.
    base_revision INTEGER NOT NULL DEFAULT 0,
    -- version counts edits to this draft, starting at 1. It is the CAS token:
    -- a mutation must name the version it read, and a mismatch is a refusal
    -- rather than a silent rebase.
    version       INTEGER NOT NULL DEFAULT 1 CHECK(version >= 1),
    content       TEXT NOT NULL,
    content_hash  TEXT NOT NULL,
    actor         TEXT NOT NULL DEFAULT '',
    created_at    DATETIME NOT NULL DEFAULT (datetime('now')),
    updated_at    DATETIME NOT NULL DEFAULT (datetime('now'))
);

CREATE INDEX IF NOT EXISTS idx_config_drafts_resource
    ON config_drafts(resource_type, resource_id);

-- A validation is a fact about one cut of a draft. It records the draft
-- version and content hash it was computed against, so a later edit
-- invalidates it rather than leaving a stale "valid" lying around.
CREATE TABLE IF NOT EXISTS config_draft_validations (
    validation_id TEXT PRIMARY KEY,
    draft_id      TEXT NOT NULL REFERENCES config_drafts(draft_id) ON DELETE CASCADE,
    draft_version INTEGER NOT NULL,
    content_hash  TEXT NOT NULL,
    base_revision INTEGER NOT NULL,
    valid         BOOLEAN NOT NULL,
    errors        TEXT NOT NULL DEFAULT '',
    actor         TEXT NOT NULL DEFAULT '',
    expires_at    DATETIME NOT NULL,
    created_at    DATETIME NOT NULL DEFAULT (datetime('now'))
);

CREATE INDEX IF NOT EXISTS idx_config_draft_validations_draft
    ON config_draft_validations(draft_id, draft_version);

-- +goose Down
DROP INDEX IF EXISTS idx_config_draft_validations_draft;
DROP TABLE IF EXISTS config_draft_validations;
DROP INDEX IF EXISTS idx_config_drafts_resource;
DROP TABLE IF EXISTS config_drafts;
