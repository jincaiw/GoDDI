package clustercoord

import (
	"database/sql"
	"fmt"
)

// SQLStore persists the coordinator state in the control database.
//
// It is a single row because a node has one coordinator state. The write is a
// plain upsert in its own transaction: the coordinator calls Save on every
// change that must survive a crash, and the term/vote pair must be durable
// together or a restart could vote twice in one term.
type SQLStore struct {
	db *sql.DB
}

// NewSQLStore returns a store backed by the given control database. The caller
// is responsible for having applied the cluster_coord_state migration.
func NewSQLStore(db *sql.DB) (*SQLStore, error) {
	if db == nil {
		return nil, fmt.Errorf("clustercoord: a database is required")
	}
	return &SQLStore{db: db}, nil
}

// Load implements Store.
func (s *SQLStore) Load() (DurableState, error) {
	var st DurableState
	err := s.db.QueryRow(
		`SELECT term, voted_for, epoch, leader FROM cluster_coord_state WHERE id = 1`,
	).Scan(&st.Term, &st.VotedFor, &st.Epoch, &st.Leader)
	if err == sql.ErrNoRows {
		// A fresh installation has no coordinator state yet. That is the zero
		// value, not an error: the first election will create the row.
		return DurableState{}, nil
	}
	if err != nil {
		return DurableState{}, fmt.Errorf("clustercoord: loading state: %w", err)
	}
	return st, nil
}

// Save implements Store.
func (s *SQLStore) Save(st DurableState) error {
	_, err := s.db.Exec(
		`INSERT INTO cluster_coord_state (id, term, voted_for, epoch, leader, updated_at)
		 VALUES (1, ?, ?, ?, ?, datetime('now'))
		 ON CONFLICT(id) DO UPDATE SET
		   term = excluded.term,
		   voted_for = excluded.voted_for,
		   epoch = excluded.epoch,
		   leader = excluded.leader,
		   updated_at = excluded.updated_at`,
		st.Term, st.VotedFor, st.Epoch, st.Leader,
	)
	if err != nil {
		return fmt.Errorf("clustercoord: saving state: %w", err)
	}
	return nil
}
