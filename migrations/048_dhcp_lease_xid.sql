-- +goose Up
-- R6-012/R12-005: when a client selects a different server, only the OFFER
-- hold belonging to that transaction may be withdrawn. A hold keyed by MAC
-- alone cannot tell two concurrent OFFERs from the same client apart, and
-- releasing the wrong one would either strand an address or free one another
-- transaction still expects. The column is additive and only ever populated
-- for 'offered' rows.
ALTER TABLE dhcp_leases ADD COLUMN xid TEXT;
CREATE INDEX IF NOT EXISTS idx_dhcp_leases_xid ON dhcp_leases(mac_address, xid);

-- +goose Down
DROP INDEX IF EXISTS idx_dhcp_leases_xid;
ALTER TABLE dhcp_leases DROP COLUMN xid;
