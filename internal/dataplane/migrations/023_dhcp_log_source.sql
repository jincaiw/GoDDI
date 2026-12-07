-- +goose Up
-- Mirror the log source column so a replicated history row keeps its origin.
ALTER TABLE dhcp_logs ADD COLUMN source TEXT NOT NULL DEFAULT 'server';

-- +goose Down
ALTER TABLE dhcp_logs DROP COLUMN source;
