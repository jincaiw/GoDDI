-- +goose Up
-- DHCPv6 pools are a separate resource from the IPv4 scope plan. The IPv4
-- scope plan still refuses IPv6 on purpose (ADR-0015), and the existing tests
-- and the T040 binding depend on that refusal. A v6 pool is therefore its own
-- object rather than an extra row in dhcp_scopes.
--
-- kind=address is IA_NA, kind=prefix_delegation is IA_PD. An IA_PD pool's
-- start/end are the aligned first/last delegatable prefix bases inside the
-- parent prefix, and delegated_prefix_length is required for that kind only.
CREATE TABLE IF NOT EXISTS dhcp_v6_pools (
    id                        TEXT PRIMARY KEY,
    scope_id                  TEXT NOT NULL REFERENCES dhcp_scopes(id) ON DELETE CASCADE,
    kind                      TEXT NOT NULL CHECK(kind IN ('address','prefix_delegation')),
    start_ip                  TEXT NOT NULL,
    end_ip                    TEXT NOT NULL,
    delegated_prefix_length   INTEGER CHECK(delegated_prefix_length IS NULL OR (delegated_prefix_length > 0 AND delegated_prefix_length <= 128)),
    enabled                   BOOLEAN NOT NULL DEFAULT TRUE,
    revision                  INTEGER NOT NULL DEFAULT 1 CHECK(revision >= 1),
    created_at                DATETIME NOT NULL DEFAULT (datetime('now')),
    updated_at                DATETIME NOT NULL DEFAULT (datetime('now'))
);

-- An address pool must not carry a delegated prefix length; a prefix
-- delegation pool must carry one. This is a data invariant, not only an API
-- validation rule, so a direct SQL write cannot create an unusable pool.
-- The CHECK is expressed with CASE so it works on SQLite versions used in the
-- lab as well as the production target.
-- +goose StatementBegin
CREATE TRIGGER IF NOT EXISTS dhcp_v6_pool_kind_check
BEFORE INSERT ON dhcp_v6_pools
BEGIN
    SELECT CASE
        WHEN NEW.kind = 'address' AND NEW.delegated_prefix_length IS NOT NULL
            THEN RAISE(ABORT, 'an address pool must not set delegated_prefix_length')
        WHEN NEW.kind = 'prefix_delegation' AND NEW.delegated_prefix_length IS NULL
            THEN RAISE(ABORT, 'a prefix_delegation pool requires delegated_prefix_length')
    END;
END;
-- +goose StatementEnd

CREATE UNIQUE INDEX IF NOT EXISTS idx_dhcp_v6_pools_scope_revision
    ON dhcp_v6_pools(scope_id, revision);

-- Exclusions are expressed in the same units as the pool: addresses for IA_NA
-- and delegated prefixes for IA_PD. A subtraction expressed in the wrong unit
-- would exclude one address of a /56 while still handing out the rest of it.
CREATE TABLE IF NOT EXISTS dhcp_v6_pool_exclusions (
    id        TEXT PRIMARY KEY,
    pool_id   TEXT NOT NULL REFERENCES dhcp_v6_pools(id) ON DELETE CASCADE,
    start_ip  TEXT NOT NULL,
    end_ip    TEXT NOT NULL,
    created_at DATETIME NOT NULL DEFAULT (datetime('now'))
);

CREATE INDEX IF NOT EXISTS idx_dhcp_v6_pool_exclusions_pool
    ON dhcp_v6_pool_exclusions(pool_id);

-- DHCPv6 identity is DUID + 4-byte IAID, not a MAC. It lives in a separate
-- table: dhcp_reservations keeps its global-UNIQUE mac_address exactly as it
-- is, because changing it is an unresolved R11-020 decision (ADR-0015).
CREATE TABLE IF NOT EXISTS dhcp_v6_reservation_identity (
    reservation_id TEXT PRIMARY KEY REFERENCES dhcp_reservations(id) ON DELETE CASCADE,
    identity_type  TEXT NOT NULL CHECK(identity_type IN ('duid_iaid_na','duid_iaid_pd')),
    client_key     TEXT NOT NULL
);

-- +goose Down
DROP INDEX IF EXISTS idx_dhcp_v6_pool_exclusions_pool;
DROP TABLE IF EXISTS dhcp_v6_pool_exclusions;
DROP INDEX IF EXISTS idx_dhcp_v6_pools_scope_revision;
DROP TRIGGER IF EXISTS dhcp_v6_pool_kind_check;
DROP TABLE IF EXISTS dhcp_v6_pools;
DROP TABLE IF EXISTS dhcp_v6_reservation_identity;
