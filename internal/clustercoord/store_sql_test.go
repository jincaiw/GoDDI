package clustercoord

import (
	"database/sql"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

// The durable half has one job that matters: a restart must not forget the vote
// it already cast in the current term. If it did, a node that restarted during
// an election could vote for a second candidate and two leaders could both
// believe they hold a majority.
func TestSQLStoreSurvivesRestartWithoutDoubleVoting(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "goddi.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE cluster_coord_state (
		id INTEGER PRIMARY KEY CHECK (id = 1),
		term INTEGER NOT NULL DEFAULT 0 CHECK (term >= 0),
		voted_for TEXT NOT NULL DEFAULT '',
		epoch INTEGER NOT NULL DEFAULT 0 CHECK (epoch >= 0),
		leader TEXT NOT NULL DEFAULT '',
		updated_at DATETIME NOT NULL DEFAULT (datetime('now')))`); err != nil {
		t.Fatal(err)
	}

	store, err := NewSQLStore(db)
	if err != nil {
		t.Fatal(err)
	}
	cfg := threeNode()
	first, err := New(cfg, store)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := first.HandleVote(VoteRequest{Term: 7, Candidate: "b"})
	if err != nil {
		t.Fatal(err)
	}
	if !resp.Granted {
		t.Fatalf("the first vote must be granted: %s", resp.Reason)
	}

	// A fresh coordinator over the same database is the restart.
	second, err := New(cfg, store)
	if err != nil {
		t.Fatal(err)
	}
	again, err := second.HandleVote(VoteRequest{Term: 7, Candidate: "c"})
	if err != nil {
		t.Fatal(err)
	}
	if again.Granted {
		t.Fatal("a restarted node voted twice in one term: the vote was not durable")
	}
	if again.Term != 7 {
		t.Fatalf("the restarted node forgot its term: got %d", again.Term)
	}
}

// A fresh installation has no row yet, and that must be the zero state rather
// than an error that stops the node from starting.
func TestSQLStoreEmptyDatabaseIsZeroState(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "goddi.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE cluster_coord_state (
		id INTEGER PRIMARY KEY CHECK (id = 1),
		term INTEGER NOT NULL DEFAULT 0,
		voted_for TEXT NOT NULL DEFAULT '',
		epoch INTEGER NOT NULL DEFAULT 0,
		leader TEXT NOT NULL DEFAULT '',
		updated_at DATETIME NOT NULL DEFAULT (datetime('now')))`); err != nil {
		t.Fatal(err)
	}
	store, err := NewSQLStore(db)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Load()
	if err != nil {
		t.Fatalf("an empty coordinator table must load as zero state: %v", err)
	}
	if st != (DurableState{}) {
		t.Fatalf("empty state = %+v, want the zero value", st)
	}
	// And the first save creates the row.
	if err := store.Save(DurableState{Term: 1, VotedFor: "a", Epoch: 1, Leader: "a"}); err != nil {
		t.Fatal(err)
	}
	if st, _ = store.Load(); st.Term != 1 || st.Leader != "a" {
		t.Fatalf("state after save = %+v", st)
	}
}

// The epoch and the leader move together, so a crash between them cannot leave
// a leader named for an epoch that does not match.
func TestSQLStoreKeepsEpochAndLeaderConsistent(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "goddi.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE cluster_coord_state (
		id INTEGER PRIMARY KEY CHECK (id = 1),
		term INTEGER NOT NULL DEFAULT 0,
		voted_for TEXT NOT NULL DEFAULT '',
		epoch INTEGER NOT NULL DEFAULT 0,
		leader TEXT NOT NULL DEFAULT '',
		updated_at DATETIME NOT NULL DEFAULT (datetime('now')))`); err != nil {
		t.Fatal(err)
	}
	store, _ := NewSQLStore(db)
	if err := store.Save(DurableState{Term: 3, VotedFor: "b", Epoch: 5, Leader: "b"}); err != nil {
		t.Fatal(err)
	}
	st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if st.Term != 3 || st.VotedFor != "b" || st.Epoch != 5 || st.Leader != "b" {
		t.Fatalf("round trip lost a field: %+v", st)
	}
}
