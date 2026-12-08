-- +goose Up
-- v2 IpamSpaces carries site ownership, VRF and a revision. These are added as
-- nullable columns so rows written through v1 keep their meaning: a NULL site
-- is an old space, not a lie that a v2 reader must paper over.
ALTER TABLE ipam_spaces ADD COLUMN site_id TEXT;
ALTER TABLE ipam_spaces ADD COLUMN vrf TEXT;
ALTER TABLE ipam_spaces ADD COLUMN revision INTEGER NOT NULL DEFAULT 1;

-- siteIds is an explicit set including the primary siteId. A separate table
-- enforces uniqueness of each pair; the application enforces the "includes
-- primary" rule because it spans rows.
CREATE TABLE IF NOT EXISTS ipam_space_sites (
    space_id TEXT NOT NULL REFERENCES ipam_spaces(id) ON DELETE CASCADE,
    site_id  TEXT NOT NULL,
    PRIMARY KEY (space_id, site_id)
);

-- +goose Down
-- The columns must go too: leaving them makes a second Up fail with
-- "duplicate column name", which is exactly what the reversibility guard
-- caught. SQLite supports DROP COLUMN from 3.35, which modernc ships.
DROP TABLE IF EXISTS ipam_space_sites;
ALTER TABLE ipam_spaces DROP COLUMN revision;
ALTER TABLE ipam_spaces DROP COLUMN vrf;
ALTER TABLE ipam_spaces DROP COLUMN site_id;
