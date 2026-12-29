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
-- A projection at the current control revision may still lack view bindings.
-- The replicator stamps this only when the full snapshot commits.
ALTER TABLE dataplane_sync_state ADD COLUMN projection_version INTEGER NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE dataplane_sync_state DROP COLUMN projection_version;
DROP TABLE dns_views;
