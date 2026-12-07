-- +goose Up
-- The v2 audit contract requires a hash on every event for tamper detection.
-- A bare content hash would let an attacker recompute it after editing a row;
-- chaining each hash to the previous one makes any middle edit detectable.
ALTER TABLE audit_logs ADD COLUMN entry_hash TEXT;
ALTER TABLE audit_logs ADD COLUMN prev_hash TEXT;


-- +goose Down
ALTER TABLE audit_logs DROP COLUMN prev_hash;
ALTER TABLE audit_logs DROP COLUMN entry_hash;
