-- +goose Up
CREATE TABLE control_operations (
 scope TEXT NOT NULL, request_key TEXT NOT NULL, digest TEXT NOT NULL,
 status INTEGER NOT NULL DEFAULT 0, response BLOB, created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
 PRIMARY KEY(scope,request_key)
);
CREATE TABLE control_challenges (
 id TEXT PRIMARY KEY, subject TEXT NOT NULL, operation TEXT NOT NULL, digest TEXT NOT NULL,
 parameters BLOB NOT NULL, expires INTEGER NOT NULL, consumed INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE control_evidence (
 id TEXT PRIMARY KEY, artifact TEXT NOT NULL UNIQUE, node TEXT NOT NULL, epoch TEXT NOT NULL,
 kind TEXT NOT NULL, digest TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'pending'
);
-- +goose Down
DROP TABLE control_evidence;
DROP TABLE control_challenges;
DROP TABLE control_operations;
