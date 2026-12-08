-- +goose Up
-- A sealed artifact is a digest-addressed byte blob. The bytes are stored in
-- the control database rather than a client-named path: SPEC §219 forbids
-- using a supplied filename as a path, and SQLite keeps the stored bytes
-- beside their metadata so seal/reject/expire is one transactional decision.
CREATE TABLE IF NOT EXISTS system_artifacts (
    id           TEXT PRIMARY KEY,
    kind         TEXT NOT NULL CHECK(kind IN
                   ('zone_import', 'ipam_import', 'backup', 'upgrade',
                    'fence_evidence', 'diagnostic')),
    sha256       TEXT NOT NULL CHECK(length(sha256) = 64
                   AND sha256 NOT GLOB '*[^0-9a-f]*'),
    size_bytes   INTEGER NOT NULL CHECK(size_bytes > 0),
    content      BLOB NOT NULL,
    owner_id     TEXT NOT NULL,
    created_at   DATETIME NOT NULL DEFAULT (datetime('now')),
    expires_at   DATETIME,
    state        TEXT NOT NULL CHECK(state IN ('sealed', 'rejected', 'expired'))
);

-- +goose Down
DROP TABLE IF EXISTS system_artifacts;
