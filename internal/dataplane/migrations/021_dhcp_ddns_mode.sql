-- +goose Up
-- The data-plane replica carries the same scope columns as the control table,
-- because a replica that cannot hold a column the control plane writes is a
-- replica that silently drops configuration. This mirrors 044 on the control
-- side; the replica never decides the mode, it only stores what it was given.
ALTER TABLE dhcp_scopes ADD COLUMN ddns_mode TEXT NOT NULL DEFAULT 'disabled';
ALTER TABLE dhcp_scopes ADD COLUMN ddns_allowed_suffixes TEXT;

-- +goose Down
ALTER TABLE dhcp_scopes DROP COLUMN ddns_allowed_suffixes;
ALTER TABLE dhcp_scopes DROP COLUMN ddns_mode;
