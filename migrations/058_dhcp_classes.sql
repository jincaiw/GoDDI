-- +goose Up
-- Client class definitions themselves are independent configuration: unlike a
-- scope or zone, a class is not applied by the configver release worker because
-- its matchExpression has no defined evaluation semantics in this build (see
-- ADR-0017). The rows are still durable and versioned, so a client can save,
-- read and audit a class definition.
CREATE TABLE IF NOT EXISTS dhcp_classes (
    id               TEXT PRIMARY KEY,
    name             TEXT NOT NULL UNIQUE,
    match_expression TEXT NOT NULL,
    priority         INTEGER NOT NULL CHECK(priority >= 0 AND priority <= 2147483647),
    revision         INTEGER NOT NULL DEFAULT 1 CHECK(revision >= 1),
    created_at       DATETIME NOT NULL DEFAULT (datetime('now')),
    updated_at       DATETIME NOT NULL DEFAULT (datetime('now'))
);

-- +goose Down
DROP TABLE IF EXISTS dhcp_classes;
