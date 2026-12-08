-- +goose Up
-- A route is a durable definition. This build does not deliver anything:
-- there is no trusted webhook/SMTP/syslog sink (ADR-0019). Storing enabled=1
-- records intent, not a proven ability to send.
CREATE TABLE IF NOT EXISTS notification_routes (
    id          TEXT PRIMARY KEY,
    name        TEXT NOT NULL UNIQUE,
    kind        TEXT NOT NULL CHECK(kind IN ('webhook', 'syslog', 'email')),
    destination TEXT NOT NULL,
    enabled     INTEGER NOT NULL CHECK(enabled IN (0, 1)),
    revision    INTEGER NOT NULL DEFAULT 1 CHECK(revision >= 1),
    created_at  DATETIME NOT NULL DEFAULT (datetime('now')),
    updated_at  DATETIME NOT NULL DEFAULT (datetime('now'))
);

-- +goose Down
DROP TABLE IF EXISTS notification_routes;
