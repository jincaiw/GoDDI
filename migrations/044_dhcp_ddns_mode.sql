-- +goose Up
-- R11-023 needs three DDNS modes. The legacy boolean only said whether the
-- server was willing to update DNS; it could not express a stateless client's
-- negotiated responsibility. The new column is additive and defaults to
-- disabled: no scope silently starts publishing A/PTR records after an upgrade.
ALTER TABLE dhcp_scopes ADD COLUMN ddns_mode TEXT NOT NULL DEFAULT 'disabled';
ALTER TABLE dhcp_scopes ADD COLUMN ddns_allowed_suffixes TEXT;

-- +goose Down
ALTER TABLE dhcp_scopes DROP COLUMN ddns_allowed_suffixes;
ALTER TABLE dhcp_scopes DROP COLUMN ddns_mode;
