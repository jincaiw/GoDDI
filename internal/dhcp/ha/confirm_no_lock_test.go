package ha

import (
	"context"
	"testing"
	"time"
)

// R6-033: waiting for the mirror must not hold the database writer.
//
// A lease confirmation waits for the peer to confirm the sequence. If that wait
// held a write transaction, every other writer on the node -- audit, facts,
// status -- would stall for the whole confirm timeout, and a slow mirror would
// freeze the control plane. The wait has to be on a condition the peer can
// signal, with the transaction closed before it starts.
//
// The proof is concurrency: a write performed while a confirmation is blocked
// succeeds quickly, so the wait demonstrably holds nothing.
func TestAWaitingConfirmDoesNotHoldTheWriter(t *testing.T) {
	primary, primaryStore, _ := startPair(t)
	// Shorten the confirm deadline so the blocked wait ends quickly.
	primary.mu.Lock()
	cfg := primary.cfg
	cfg.ConfirmTimeout = 300 * time.Millisecond
	primary.mu.Unlock()

	// A binding whose mirror will never confirm it: the peer link is up but the
	// confirmation that the caller waits for is not delivered.
	blocking, err := primary.enqueue(LeaseRow{ID: "blocked", ScopeID: "scope-1",
		IPAddress: "10.9.0.1", MACAddress: "aa:bb:cc:dd:ee:01"})
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		done <- primary.ConfirmFacts(context.Background(), LeaseRow{ID: "blocked"}, blocking)
	}()

	// Give the wait time to settle into its select, then write from the
	// outside. If the wait held the writer, this write would block until the
	// confirm timeout expires.
	time.Sleep(100 * time.Millisecond)
	writeStart := time.Now()
	if err := setMetaText(primaryStore.DB, metaAckedSeq, "12345"); err != nil {
		t.Fatalf("a concurrent write failed while a confirm was waiting: %v", err)
	}
	writeElapsed := time.Since(writeStart)

	confirmErr := <-done
	<-time.After(0)

	if confirmErr == nil {
		t.Fatal("a confirmation with no peer answer succeeded, want a timeout")
	}
	if writeElapsed > 150*time.Millisecond {
		t.Fatalf("the concurrent write took %s while a confirm was waiting: the wait holds the writer",
			writeElapsed.Round(time.Millisecond))
	}
}
