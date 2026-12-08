-- +goose Up
-- A release request is durable intent, not the release itself. The lease may
-- still be serving a client; nothing here frees the address or advances the
-- lease generation. A trusted release path or conservative expiry must do that.
CREATE TABLE IF NOT EXISTS dhcp_lease_release_requests (
    id             TEXT PRIMARY KEY,
    lease_id       TEXT NOT NULL UNIQUE REFERENCES dhcp_leases(id) ON DELETE CASCADE,
    expected_version INTEGER NOT NULL CHECK(expected_version >= 0),
    reason         TEXT NOT NULL,
    actor          TEXT NOT NULL,
    state          TEXT NOT NULL CHECK(state IN ('pending', 'completed')),
    created_at     DATETIME NOT NULL DEFAULT (datetime('now'))
);

-- +goose Down
DROP TABLE IF EXISTS dhcp_lease_release_requests;
