-- +goose Up
-- An asset is a named device with an optional MAC, description and site.
-- mac is nullable: an asset declared before its hardware is known must still
-- be recordable, and a NULL must not be reported as an empty string.
CREATE TABLE IF NOT EXISTS ipam_assets (
    id          TEXT PRIMARY KEY,
    name        TEXT NOT NULL UNIQUE,
    mac         TEXT,
    description TEXT,
    site_id     TEXT,
    revision    INTEGER NOT NULL DEFAULT 1 CHECK(revision >= 1),
    created_at  DATETIME NOT NULL DEFAULT (datetime('now')),
    updated_at  DATETIME NOT NULL DEFAULT (datetime('now'))
);

-- +goose Down
DROP TABLE IF EXISTS ipam_assets;
