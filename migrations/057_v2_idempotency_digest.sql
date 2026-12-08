-- +goose Up
-- The idempotency contract covers the request identity: a retry with the same
-- key but a different body/query/artifact/draft CAS is a conflict, not a replay.
-- NULL means a record written before this column existed; those rows are
-- treated as legacy and are never used to reject a request they cannot compare.
ALTER TABLE v2_idempotency ADD COLUMN request_digest TEXT;

-- +goose Down
-- SQLite cannot drop a column in place; this migration is forward-only in the
-- same way the earlier additive migrations are. The down path leaves the
-- column, which is harmless because it is nullable and read defensively.
SELECT 1;
