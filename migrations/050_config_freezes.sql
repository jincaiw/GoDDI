-- +goose Up
-- R6-011: a resource in a state nobody can explain must stop changing until
-- somebody looks. The reason is stored so the freeze is traceable rather than
-- a bare flag, and the freeze is per resource so one doubt does not stop an
-- operator fixing a different resource.
CREATE TABLE IF NOT EXISTS config_freezes (
    resource_type TEXT NOT NULL,
    resource_id   TEXT NOT NULL,
    reason        TEXT NOT NULL,
    actor         TEXT NOT NULL DEFAULT '',
    frozen_at     DATETIME NOT NULL DEFAULT (datetime('now')),
    PRIMARY KEY (resource_type, resource_id)
);

-- +goose Down
DROP TABLE IF EXISTS config_freezes;
