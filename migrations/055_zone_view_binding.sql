-- +goose Up
-- A zone belongs to a view (split-horizon DNS). NULL means a global zone
-- visible to every client regardless of which view claims them.
ALTER TABLE dns_zones ADD COLUMN view_id TEXT;

-- +goose Down
ALTER TABLE dns_zones DROP COLUMN view_id;
