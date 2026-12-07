-- +goose Up
-- T031: a lease history row must say where it came from, not only what
-- happened. Without a source an auditor cannot tell a client-driven event from
-- an operator action, and the timeline is ambiguous.
ALTER TABLE dhcp_logs ADD COLUMN source TEXT NOT NULL DEFAULT 'server';
CREATE INDEX IF NOT EXISTS idx_dhcp_logs_source ON dhcp_logs(source);

-- +goose Down
DROP INDEX IF EXISTS idx_dhcp_logs_source;
ALTER TABLE dhcp_logs DROP COLUMN source;
