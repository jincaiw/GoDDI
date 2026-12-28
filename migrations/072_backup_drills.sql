-- +goose Up
-- Evidence belongs to an immutable file digest and is never inferred from
-- the presence of a backup job. Contains no exported records or settings.
CREATE TABLE backup_drills (
    id TEXT PRIMARY KEY,
    job_id TEXT NOT NULL REFERENCES backup_jobs(id) ON DELETE CASCADE,
    digest TEXT NOT NULL,
    actor TEXT NOT NULL,
    started INTEGER NOT NULL,
    duration_ms INTEGER NOT NULL CHECK(duration_ms>=0),
    status TEXT NOT NULL CHECK(status IN ('passed','failed')),
    gaps TEXT NOT NULL CHECK(json_valid(gaps))
);
CREATE INDEX backup_drills_latest ON backup_drills(job_id,digest,started DESC);
-- +goose Down
DROP TABLE backup_drills;
