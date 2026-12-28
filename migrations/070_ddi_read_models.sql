-- +goose Up
-- Preserve the verified observation as the source of truth. The partial index
-- accelerates an as-of lookup without making another copy of client data.
CREATE INDEX idx_ddi_address_events ON dhcp_ipam_observation_events(
    json_extract(payload,'$.space_id'), json_extract(payload,'$.ip'),
    julianday(occurred_at) DESC, sequence DESC
) WHERE status='done' AND entity='dhcp_lease';
CREATE INDEX idx_ddi_address_changes ON ipam_history(space_id, ip_address, created_at DESC);
CREATE INDEX idx_ddi_mac_search ON ipam_addresses(lower(replace(replace(replace(mac_address, ':',''),'-',''),'.','')));

-- These fields record the plan at the time of a new change. Historical rows
-- deliberately remain NULL. Backfilling from today's owner is misleading.
ALTER TABLE ipam_history ADD COLUMN plan_owner TEXT;
ALTER TABLE ipam_history ADD COLUMN plan_hostname TEXT;
CREATE INDEX idx_ddi_forward_changes ON dns_zone_changes(value, created_at DESC) WHERE type IN ('A','AAAA');
CREATE INDEX idx_ddi_reverse_changes ON dns_zone_changes(name, created_at DESC) WHERE type='PTR';

-- +goose Down
DROP INDEX IF EXISTS idx_ddi_reverse_changes;
DROP INDEX IF EXISTS idx_ddi_forward_changes;
ALTER TABLE ipam_history DROP COLUMN plan_hostname;
ALTER TABLE ipam_history DROP COLUMN plan_owner;
DROP INDEX IF EXISTS idx_ddi_mac_search;
DROP INDEX IF EXISTS idx_ddi_address_changes;
DROP INDEX IF EXISTS idx_ddi_address_events;

