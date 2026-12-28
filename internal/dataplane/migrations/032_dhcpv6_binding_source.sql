-- +goose Up
-- Leave historical scope labels untouched. A renewal can establish the pool
-- only after the current owner matches both the identity and the resource.
ALTER TABLE dhcp_v6_bindings ADD COLUMN pool_id TEXT NOT NULL DEFAULT '';
ALTER TABLE dhcp_v6_bindings ADD COLUMN changed_at DATETIME;
CREATE INDEX idx_dhcp_v6_bindings_identity ON dhcp_v6_bindings(duid,iaid,ia_kind,status);
CREATE INDEX idx_dhcp_v6_bindings_pool ON dhcp_v6_bindings(scope_id,pool_id,status);

-- +goose Down
DROP INDEX IF EXISTS idx_dhcp_v6_bindings_pool;
DROP INDEX IF EXISTS idx_dhcp_v6_bindings_identity;
ALTER TABLE dhcp_v6_bindings DROP COLUMN changed_at;
ALTER TABLE dhcp_v6_bindings DROP COLUMN pool_id;
