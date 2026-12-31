-- +goose Up
-- Owned by the serving plane. Only transitions are durable. A missed poll,
-- disabled scope or process restart is never evidence of recovery.
CREATE TABLE dhcp_pool_incidents(
 id TEXT PRIMARY KEY,
 scope_id TEXT NOT NULL,
 scope_name TEXT NOT NULL,
 first_low INTEGER NOT NULL,
 fired INTEGER NOT NULL,
 threshold INTEGER NOT NULL,
 delay_seconds INTEGER NOT NULL,
 free_at_start INTEGER NOT NULL,
 recovered INTEGER,
 free_at_end INTEGER
);
CREATE UNIQUE INDEX dhcp_incident_open ON dhcp_pool_incidents(scope_id) WHERE recovered IS NULL;
CREATE INDEX dhcp_incident_time ON dhcp_pool_incidents(fired DESC,scope_id);

-- +goose Down
DROP TABLE dhcp_pool_incidents;
