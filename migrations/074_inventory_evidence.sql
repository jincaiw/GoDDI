-- +goose Up
-- Evidence snapshots survive edits to the catalog. Source data is passive
-- and never gets a write path to the IPAM allocation or the live lease.
CREATE TABLE ipam_inventory_observations (
    id TEXT PRIMARY KEY,
    site_id TEXT NOT NULL,
    space_id TEXT NOT NULL,
    subnet_id TEXT NOT NULL,
    ip_address TEXT NOT NULL,
    asset_id TEXT NOT NULL,
    name TEXT NOT NULL,
    mac TEXT NOT NULL,
    source TEXT NOT NULL,
    observed_at INTEGER NOT NULL,
    actor TEXT NOT NULL,
    batch_id TEXT NOT NULL,
    UNIQUE(space_id,ip_address,site_id,source,observed_at,name,mac)
);
CREATE INDEX inventory_by_address ON ipam_inventory_observations(space_id,ip_address,observed_at DESC);
CREATE INDEX inventory_by_asset ON ipam_inventory_observations(asset_id,observed_at DESC);
CREATE TABLE ipam_inventory_reviews (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    space_id TEXT NOT NULL,
    ip_address TEXT NOT NULL,
    evidence TEXT NOT NULL,
    action TEXT NOT NULL CHECK(action IN ('confirm','ignore','handoff')),
    actor TEXT NOT NULL,
    owner TEXT NOT NULL,
    note TEXT NOT NULL,
    until_ms INTEGER NOT NULL,
    created_at INTEGER NOT NULL
);
CREATE INDEX inventory_review_by_address ON ipam_inventory_reviews(space_id,ip_address,id DESC);
CREATE INDEX lease_evidence_address ON dhcp_ipam_observation_events(
    json_extract(payload,'$.space_id'), json_extract(payload,'$.ip'), julianday(occurred_at) DESC, sequence DESC
) WHERE entity='dhcp_lease' AND status='done';
-- +goose Down
DROP INDEX lease_evidence_address;
DROP TABLE ipam_inventory_reviews;
DROP TABLE ipam_inventory_observations;
