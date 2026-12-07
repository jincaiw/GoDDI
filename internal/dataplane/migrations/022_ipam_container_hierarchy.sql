-- +goose Up
-- Mirror the control-side hierarchy columns so the replicated subnet projection
-- cannot silently drop a topology decision.
ALTER TABLE ipam_subnets ADD COLUMN parent_id TEXT;
ALTER TABLE ipam_subnets ADD COLUMN kind TEXT NOT NULL DEFAULT 'SUBNET';
ALTER TABLE ipam_subnets ADD COLUMN topology_revision INTEGER NOT NULL DEFAULT 1;

-- +goose Down
ALTER TABLE ipam_subnets DROP COLUMN topology_revision;
ALTER TABLE ipam_subnets DROP COLUMN kind;
ALTER TABLE ipam_subnets DROP COLUMN parent_id;
