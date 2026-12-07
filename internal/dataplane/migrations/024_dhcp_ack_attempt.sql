-- +goose Up
-- A durable attempt, not "the packet went out". The server cannot know whether
-- a datagram reached the client, so the promise it makes must cover the whole
-- window in which a send could still be in flight: latest_send_ms bounds when a
-- late ACK may still go out, and safe_reuse_ms is the earliest moment the
-- address may be handed to anybody else.
--
-- The CHECK is the contract: safe_reuse must be at least one full lease plus
-- the network margin beyond the last possible send. A shorter window would let
-- a second client take an address while the first still believes it owns it.
CREATE TABLE IF NOT EXISTS dhcp_ack_attempt (
    attempt_id        TEXT PRIMARY KEY,
    lease_id          TEXT NOT NULL,
    lease_version     INTEGER NOT NULL CHECK(lease_version >= 1),
    latest_send_ms    INTEGER NOT NULL CHECK(latest_send_ms >= 0),
    lease_duration_s  INTEGER NOT NULL CHECK(lease_duration_s BETWEEN 1 AND 4294967294),
    network_margin_ms INTEGER NOT NULL CHECK(network_margin_ms >= 0),
    safe_reuse_ms     INTEGER NOT NULL CHECK(safe_reuse_ms >= latest_send_ms),
    created_ms        INTEGER NOT NULL CHECK(created_ms >= 0),
    -- One attempt per lease version: a retransmission of the same promise must
    -- not be able to mint a second, later window for the same commitment.
    UNIQUE(lease_id, lease_version),
    CHECK(safe_reuse_ms - latest_send_ms >= lease_duration_s * 1000 + network_margin_ms)
);

CREATE INDEX IF NOT EXISTS idx_dhcp_ack_attempt_lease
    ON dhcp_ack_attempt(lease_id, lease_version);

-- +goose Down
DROP INDEX IF EXISTS idx_dhcp_ack_attempt_lease;
DROP TABLE IF EXISTS dhcp_ack_attempt;
