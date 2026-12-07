-- +goose Up
-- cluster_coord_state is the durable half of the ADR-0005 coordinator: the
-- election term, the vote this node cast in that term, the fencing epoch, and
-- the leader that holds it.
--
-- The vote has to be durable before it is sent, or a node that restarts mid
-- election can vote twice in one term and two candidates can both believe they
-- hold a majority. That is why this is a table and not process memory.
--
-- Single-row by design: one node has one coordinator state. The CHECK keeps a
-- second row from appearing by accident.
CREATE TABLE IF NOT EXISTS cluster_coord_state (
    id         INTEGER PRIMARY KEY CHECK (id = 1),
    term       INTEGER NOT NULL DEFAULT 0 CHECK (term >= 0),
    voted_for  TEXT NOT NULL DEFAULT '',
    epoch      INTEGER NOT NULL DEFAULT 0 CHECK (epoch >= 0),
    leader     TEXT NOT NULL DEFAULT '',
    updated_at DATETIME NOT NULL DEFAULT (datetime('now'))
);

-- +goose Down
DROP TABLE IF EXISTS cluster_coord_state;
