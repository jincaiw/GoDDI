-- +goose Up
-- SPEC §151: VLAN 1-4094 are business VLANs; 0 and 4095 are reserved. The
-- CHECK enforces this at the storage boundary so no write path can create an
-- unusable VLAN. A number is unique within a space, not globally.
CREATE TABLE IF NOT EXISTS ipam_vlans (
    id         TEXT PRIMARY KEY,
    site_id    TEXT NOT NULL,
    space_id   TEXT NOT NULL,
    number     INTEGER NOT NULL CHECK(number >= 1 AND number <= 4094),
    name       TEXT NOT NULL,
    revision   INTEGER NOT NULL DEFAULT 1 CHECK(revision >= 1),
    created_at DATETIME NOT NULL DEFAULT (datetime('now')),
    updated_at DATETIME NOT NULL DEFAULT (datetime('now')),
    UNIQUE(space_id, number)
);

-- +goose Down
DROP TABLE IF EXISTS ipam_vlans;
