-- +goose Up
-- A site is an independent identity with a stable UUID: renaming it or moving
-- a space must not change the ownership domain (SPEC §151).
CREATE TABLE IF NOT EXISTS ipam_sites (
    id          TEXT PRIMARY KEY,
    name        TEXT NOT NULL UNIQUE,
    description TEXT,
    revision    INTEGER NOT NULL DEFAULT 1 CHECK(revision >= 1),
    created_at  DATETIME NOT NULL DEFAULT (datetime('now')),
    updated_at  DATETIME NOT NULL DEFAULT (datetime('now'))
);

-- +goose Down
DROP TABLE IF EXISTS ipam_sites;
