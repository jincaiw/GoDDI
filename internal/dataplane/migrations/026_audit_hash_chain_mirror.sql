-- +goose Up
-- The control archive now chains audit hashes. This plane's append-only audit
-- mirror must carry the same columns or the two planes drift -- a fact the
-- cross-plane column guard checks. The mirror stays write-once here; the
-- authoritative chain is computed on the control side.
ALTER TABLE audit_logs ADD COLUMN entry_hash TEXT;
ALTER TABLE audit_logs ADD COLUMN prev_hash TEXT;

-- +goose Down
ALTER TABLE audit_logs DROP COLUMN prev_hash;
ALTER TABLE audit_logs DROP COLUMN entry_hash;
