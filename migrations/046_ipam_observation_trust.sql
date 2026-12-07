-- +goose Up
-- R11-028/T038: an observation must carry how much it can be trusted and the
-- raw source facts that produced it. "free" from an untrusted or stale probe
-- is not evidence that an address is reusable, so the base state stays
-- unknown; conflict remains a separate fact and is never downgraded.
ALTER TABLE ipam_address_observations ADD COLUMN trust_level TEXT NOT NULL DEFAULT 'untrusted';
ALTER TABLE ipam_address_observations ADD COLUMN raw_source TEXT;
ALTER TABLE ipam_address_observations ADD COLUMN raw_observed_at DATETIME;
ALTER TABLE ipam_address_observations ADD COLUMN expires_at DATETIME;

CREATE INDEX IF NOT EXISTS idx_ipam_observations_trust
    ON ipam_address_observations(trust_level);
CREATE INDEX IF NOT EXISTS idx_ipam_observations_expiry
    ON ipam_address_observations(expires_at);

-- +goose Down
DROP INDEX IF EXISTS idx_ipam_observations_expiry;
DROP INDEX IF EXISTS idx_ipam_observations_trust;
ALTER TABLE ipam_address_observations DROP COLUMN expires_at;
ALTER TABLE ipam_address_observations DROP COLUMN raw_observed_at;
ALTER TABLE ipam_address_observations DROP COLUMN raw_source;
ALTER TABLE ipam_address_observations DROP COLUMN trust_level;
