-- +goose Up
-- Zone bindings were introduced in 027. Store the corresponding selectors
-- in the same transaction that replaces zones and records.
CREATE TABLE dns_views (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL UNIQUE,
    source_cidrs TEXT NOT NULL DEFAULT '[]',
    priority INTEGER NOT NULL DEFAULT 0,
    revision INTEGER NOT NULL DEFAULT 1
);
-- Previously replicated zones did not include view_id. Force a fresh
-- projection on the next sync even if the control revision did not advance.
UPDATE dataplane_sync_state SET source_revision=-1 WHERE domain='dns';

-- +goose Down
DROP TABLE dns_views;
