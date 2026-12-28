-- +goose Up
-- Read-only copy for the DHCP request path. Identity changes arrive with
-- reservations in a single configuration snapshot.
CREATE TABLE dhcp_reservation_identity (
    reservation_id TEXT PRIMARY KEY,
    scope_id TEXT NOT NULL,
    identity_type TEXT NOT NULL,
    client_key TEXT NOT NULL,
    ip_address TEXT NOT NULL,
    enabled BOOLEAN NOT NULL,
    created_at DATETIME NOT NULL,
    UNIQUE(scope_id, identity_type, client_key)
);
CREATE INDEX idx_dhcp_identity_scope_ip ON dhcp_reservation_identity(scope_id,ip_address);

-- +goose Down
DROP TABLE dhcp_reservation_identity;
