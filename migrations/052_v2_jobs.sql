-- +goose Up
-- A v2 publish returns 202 with a job the client polls. The job records what
-- was durably accepted; it does not claim the data plane applied it.
CREATE TABLE IF NOT EXISTS v2_jobs (
    job_id       TEXT PRIMARY KEY,
    request_id   TEXT NOT NULL,
    status       TEXT NOT NULL,
    commit_state TEXT NOT NULL,
    result       TEXT,
    problem      TEXT,
    revision_id  TEXT,
    created_at   DATETIME NOT NULL DEFAULT (datetime('now')),
    updated_at   DATETIME NOT NULL DEFAULT (datetime('now'))
);

-- +goose Down
DROP TABLE IF EXISTS v2_jobs;
