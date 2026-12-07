-- +goose Up
-- Split-horizon DNS views. A view selects which zones a client may see based
-- on its source address. source_cidrs is a JSON array of canonical CIDRs.
CREATE TABLE IF NOT EXISTS dns_views (
    id            TEXT PRIMARY KEY,
    name          TEXT NOT NULL UNIQUE,
    source_cidrs  TEXT NOT NULL DEFAULT '[]',
    priority      INTEGER NOT NULL DEFAULT 0,
    revision      INTEGER NOT NULL DEFAULT 1
);

-- +goose Down
DROP TABLE IF EXISTS dns_views;
