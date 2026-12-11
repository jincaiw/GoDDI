-- +goose Up
-- Two clients claiming one DHCPv6 address must not both become active.
--
-- The bindings table's only uniqueness was on id, which is DUID+IAID: the
-- client's own row. Two clients racing a REQUEST for the same address both read
-- the same taken set and both committed, because nothing on the schema side
-- disagreed. The partial index makes held addresses unique in the database, so
-- the loser's commit fails and its caller can re-allocate and retry.
CREATE UNIQUE INDEX IF NOT EXISTS idx_dhcp_v6_bindings_held_address
    ON dhcp_v6_bindings (scope_id, address, prefix_len)
    WHERE status IN ('active', 'offered');

-- +goose Down
DROP INDEX IF EXISTS idx_dhcp_v6_bindings_held_address;
