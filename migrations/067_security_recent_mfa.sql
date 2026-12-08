-- +goose Up
-- High-risk security mutations require a recent MFA proof on the same browser
-- session. The marker is durable so a process restart cannot turn a completed
-- reauthentication into an unproven request.
CREATE TABLE IF NOT EXISTS security_recent_mfa (
    session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
    user_id     TEXT NOT NULL,
    verified_at DATETIME NOT NULL,
    expires_at DATETIME NOT NULL
);

ALTER TABLE users ADD COLUMN revision INTEGER NOT NULL DEFAULT 1;
ALTER TABLE roles ADD COLUMN revision INTEGER NOT NULL DEFAULT 1;
ALTER TABLE api_tokens ADD COLUMN revision INTEGER NOT NULL DEFAULT 1;

-- +goose Down
DROP TABLE IF EXISTS security_recent_mfa;
ALTER TABLE api_tokens DROP COLUMN revision;
ALTER TABLE roles DROP COLUMN revision;
ALTER TABLE users DROP COLUMN revision;
