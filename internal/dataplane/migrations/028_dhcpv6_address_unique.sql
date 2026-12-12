-- +goose Up
-- Two clients claiming one DHCPv6 address must not both become active.
--
-- The bindings table's only uniqueness was on id, which is DUID+IAID: the
-- client's own row. Two clients racing a REQUEST for the same address both read
-- the same taken set and both committed, because nothing on the schema side
-- disagreed. The partial index makes held addresses unique in the database, so
-- the loser's commit fails and its caller can re-allocate and retry.
-- The race this closes may already have written two held rows for one address on
-- an existing deployment, and CREATE UNIQUE INDEX would then fail the upgrade --
-- the DHCP process would refuse to start, with no diagnostic beyond a constraint
-- error.
--
-- The older of such a pair is removed rather than demoted: the two rows were
-- written by a check-then-admit race, so neither ever had an exclusive claim, and
-- the newer row is what a fresh allocation converges to. Removing a duplicate is a
-- repair of a row that should never have existed, not a rewrite of the column this
-- migration adds -- which is why it is a DELETE and not an UPDATE.
DELETE FROM dhcp_v6_bindings
 WHERE status IN ('active', 'offered')
   AND EXISTS (
       SELECT 1 FROM dhcp_v6_bindings newer
        WHERE newer.scope_id = dhcp_v6_bindings.scope_id
          AND newer.address = dhcp_v6_bindings.address
          AND newer.prefix_len = dhcp_v6_bindings.prefix_len
          AND newer.status IN ('active', 'offered')
          AND (newer.lease_start > dhcp_v6_bindings.lease_start
               OR (newer.lease_start = dhcp_v6_bindings.lease_start
                   AND newer.generation > dhcp_v6_bindings.generation))
   );

CREATE UNIQUE INDEX IF NOT EXISTS idx_dhcp_v6_bindings_held_address
    ON dhcp_v6_bindings (scope_id, address, prefix_len)
    WHERE status IN ('active', 'offered');

-- +goose Down
DROP INDEX IF EXISTS idx_dhcp_v6_bindings_held_address;
