-- +goose Up
-- A receipt and its inverse steps commit with the rows. No uploaded CSV,
-- cell values or credentials are stored here.
CREATE TABLE ddi_import_batches (
    id TEXT PRIMARY KEY,
    actor TEXT NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN ('addresses','reservations','records','assets')),
    input_hash TEXT NOT NULL,
    digest TEXT NOT NULL,
    created INTEGER NOT NULL CHECK(created > 0),
    unchanged INTEGER NOT NULL CHECK(unchanged >= 0),
    steps TEXT NOT NULL CHECK(json_valid(steps)),
    committed_at INTEGER NOT NULL,
    UNIQUE(actor,kind,digest)
);
CREATE INDEX ddi_import_actor ON ddi_import_batches(actor,kind,committed_at DESC);

-- +goose Down
DROP TABLE ddi_import_batches;
