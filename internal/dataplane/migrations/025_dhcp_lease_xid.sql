-- +goose Up
-- Mirror the transaction id so a replicated offer hold keeps the identity that
-- decides whether it may be withdrawn.
ALTER TABLE dhcp_leases ADD COLUMN xid TEXT;

-- +goose Down
ALTER TABLE dhcp_leases DROP COLUMN xid;
