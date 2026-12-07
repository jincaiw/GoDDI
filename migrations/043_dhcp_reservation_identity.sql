-- +goose Up
-- DHCP client identity is scoped, not global: the same MAC may legitimately be
-- used in two different network spaces, and a DHCPv6 client is identified by
-- DUID+IAID rather than a MAC at all. The legacy dhcp_reservations.mac_address
-- global UNIQUE stays in place for compatibility; this table is the authoritative
-- identity map for the scoped lookup path and refuses a conflicting identity
-- inside one scope.
CREATE TABLE IF NOT EXISTS dhcp_reservation_identity (
    reservation_id TEXT PRIMARY KEY,
    scope_id       TEXT NOT NULL REFERENCES dhcp_scopes(id) ON DELETE CASCADE,
    identity_type  TEXT NOT NULL CHECK(identity_type IN ('mac','client_id','duid_iaid_na','duid_iaid_pd')),
    client_key     TEXT NOT NULL,
    ip_address     TEXT NOT NULL,
    enabled        BOOLEAN NOT NULL DEFAULT TRUE,
    created_at     DATETIME NOT NULL DEFAULT (datetime('now')),
    -- One identity may resolve to only one reservation inside a scope.
    UNIQUE(scope_id, identity_type, client_key)
);

CREATE INDEX IF NOT EXISTS idx_dhcp_reservation_identity_scope_ip
    ON dhcp_reservation_identity(scope_id, ip_address);

-- Identity conflicts are refusals, not silent overwrites. The audit row is
-- append-only so an operator can see who tried to claim the same identity.
CREATE TABLE IF NOT EXISTS dhcp_identity_conflict_audit (
    id             TEXT PRIMARY KEY,
    scope_id       TEXT NOT NULL,
    identity_type  TEXT NOT NULL,
    client_key     TEXT NOT NULL,
    attempted_ip   TEXT NOT NULL,
    existing_reservation_id TEXT NOT NULL,
    reason         TEXT NOT NULL,
    occurred_at    DATETIME NOT NULL DEFAULT (datetime('now'))
);

-- +goose Down
DROP TABLE IF EXISTS dhcp_identity_conflict_audit;
DROP INDEX IF EXISTS idx_dhcp_reservation_identity_scope_ip;
DROP TABLE IF EXISTS dhcp_reservation_identity;
