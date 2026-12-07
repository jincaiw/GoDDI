-- +goose Up
-- A draft that has been published is an audit record: it may no longer be
-- discarded, and its v2 view may report the revision it produced. Before this
-- column there was no durable link from a draft to what it became, so a delete
-- could erase the only trace of a published change.
ALTER TABLE config_drafts ADD COLUMN published_revision INTEGER;

-- +goose Down
ALTER TABLE config_drafts DROP COLUMN published_revision;
