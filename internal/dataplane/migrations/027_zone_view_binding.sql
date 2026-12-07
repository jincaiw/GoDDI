-- +goose Up
-- The control archive binds zones to split-horizon views. The data-plane
-- replica must carry the same column or the cross-plane column guard fails.
-- The replica never evaluates view membership; the authoritative decision is
-- made on the control side before an answer is served.
ALTER TABLE dns_zones ADD COLUMN view_id TEXT;

-- +goose Down
ALTER TABLE dns_zones DROP COLUMN view_id;
