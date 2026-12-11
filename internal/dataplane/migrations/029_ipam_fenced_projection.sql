-- +goose Up
-- Addresses IPAM has fenced off, projected into the lease plane.
--
-- The DHCP allocator's availability query reads dhcp_leases and
-- dhcp_reservations and nothing else. ipam_addresses lives in the control
-- database and carries the one place an operator records that an address is a
-- gateway, excluded, reserved, static or in conflict -- so an address fenced in
-- IPAM but sitting inside a pool was handed to a client, and the disagreement was
-- only ever reported after the fact.
--
-- This is the projection that lets the allocator see it. It holds only the
-- fenced rows: an address is absent from here when it is ordinary, so the table
-- stays small and the allocation query stays a set membership test.
CREATE TABLE IF NOT EXISTS ipam_fenced_addresses (
    ip_address TEXT PRIMARY KEY,
    status     TEXT NOT NULL,
    subnet_id  TEXT
);

-- +goose Down
DROP TABLE IF EXISTS ipam_fenced_addresses;
