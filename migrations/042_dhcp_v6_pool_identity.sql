-- +goose Up
-- A scope may own several pools: one IA_NA pool and one IA_PD pool at minimum.
-- The 041 index keyed (scope_id, revision), so inserting a second pool for a
-- scope silently replaced the first one. A pool's identity is its id, and a
-- duplicate declaration is the same (scope, kind, endpoints, revision).
DROP INDEX IF EXISTS idx_dhcp_v6_pools_scope_revision;
CREATE UNIQUE INDEX IF NOT EXISTS idx_dhcp_v6_pool_declaration
    ON dhcp_v6_pools(scope_id, kind, start_ip, end_ip, revision);

-- +goose Down
DROP INDEX IF EXISTS idx_dhcp_v6_pool_declaration;
CREATE UNIQUE INDEX IF NOT EXISTS idx_dhcp_v6_pools_scope_revision
    ON dhcp_v6_pools(scope_id, revision);
