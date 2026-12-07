-- +goose Up
-- A retried v2 mutation must return the same result rather than issue the
-- command twice. The key is scoped to an operation so the same key on a
-- different endpoint cannot collide.
CREATE TABLE IF NOT EXISTS v2_idempotency (
    scope       TEXT NOT NULL,
    key         TEXT NOT NULL,
    status      INTEGER NOT NULL,
    response    BLOB NOT NULL,
    created_at  DATETIME NOT NULL DEFAULT (datetime('now')),
    PRIMARY KEY (scope, key)
);

-- +goose Down
DROP TABLE IF EXISTS v2_idempotency;
