-- +goose Up
-- An import preview is a read-only verdict about one draft cut. It is persisted
-- because the subsequent import must be able to name the same cut, actor and
-- parse result; it never changes the draft version or the active plane.
CREATE TABLE IF NOT EXISTS import_previews (
    preview_id    TEXT PRIMARY KEY,
    kind          TEXT NOT NULL CHECK(kind IN ('zone_import', 'ipam_import')),
    draft_id      TEXT NOT NULL,
    draft_version INTEGER NOT NULL CHECK(draft_version >= 1),
    content_hash  TEXT NOT NULL,
    input_hash    TEXT NOT NULL,
    actor         TEXT NOT NULL,
    errors        TEXT NOT NULL,
    warnings      TEXT NOT NULL,
    valid         INTEGER NOT NULL CHECK(valid IN (0, 1)),
    expires_at    DATETIME NOT NULL,
    created_at    DATETIME NOT NULL DEFAULT (datetime('now'))
);

-- +goose Down
DROP TABLE IF EXISTS import_previews;
