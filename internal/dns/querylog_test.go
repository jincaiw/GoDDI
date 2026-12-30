package dns

import (
	"context"
	"database/sql"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func queryLogWriterDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE dns_query_logs (
		id TEXT PRIMARY KEY, client_ip TEXT, client_port INTEGER, protocol TEXT,
		query_name TEXT, query_type TEXT, response_code TEXT, response_time_ms REAL,
		upstream TEXT, cached BOOLEAN, blocked BOOLEAN)`); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestQueryLoggerCloseWritesPartialBatchOnce(t *testing.T) {
	db := queryLogWriterDB(t)
	ql := NewQueryLogger(db, 0)
	ql.Log(QueryLogEntry{ID: "one"})
	ql.Log(QueryLogEntry{ID: "two"})
	// Wait for the writer to take the entries out of the queue. A partial
	// batch in the writer used to be flushed both before and after draining.
	deadline := time.Now().Add(5 * time.Second)
	for len(ql.entries) > 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	ql.Close()
	s := ql.Stats()
	if s.Written != 2 || s.ExecFailures != 0 || s.QueueDepth != 0 {
		t.Fatalf("unexpected final batch stats: %+v", s)
	}
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM dns_query_logs").Scan(&n); err != nil || n != 2 {
		t.Fatalf("stored %d entries, want two distinct rows, err=%v", n, err)
	}
}

func TestQueryLoggerConcurrentCloseDrainsAcceptedEntries(t *testing.T) {
	db := queryLogWriterDB(t)
	ql := NewQueryLogger(db, 0)
	// At least two full batches and a tail are accepted before shutdown.
	for range 211 {
		ql.Log(QueryLogEntry{QueryName: "queued.example."})
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 8 {
		wg.Go(func() {
			<-start
			for range 100 {
				ql.Log(QueryLogEntry{QueryName: "concurrent.example."})
			}
		})
	}
	for range 4 {
		wg.Go(func() {
			<-start
			ql.Close()
		})
	}
	close(start)
	wg.Wait()
	ql.Log(QueryLogEntry{QueryName: "late.example."})
	ql.Close()
	stats := ql.Stats()
	var rows, queued, late int64
	if err := db.QueryRow(`SELECT COUNT(*), SUM(query_name = 'queued.example.'),
		SUM(query_name = 'late.example.') FROM dns_query_logs`).Scan(&rows, &queued, &late); err != nil {
		t.Fatal(err)
	}
	if queued != 211 || late != 0 || stats.Written != rows || stats.QueueDepth != 0 ||
		stats.ExecFailures != 0 || stats.DroppedFull != 0 {
		t.Fatalf("queued=%d late=%d rows=%d stats=%+v", queued, late, rows, stats)
	}
}

func TestQueryLoggerStatsTracksWriterFailures(t *testing.T) {
	ql := NewQueryLogger(nil, 0)
	defer ql.Close()

	ql.flush([]QueryLogEntry{{ID: "one"}, {ID: "two"}})
	stats := ql.Stats()
	if stats.BeginFailures != 2 {
		t.Fatalf("BeginFailures = %d, want 2", stats.BeginFailures)
	}
	if stats.Written != 0 {
		t.Fatalf("Written = %d, want 0", stats.Written)
	}
	if stats.QueueCapacity != 10000 {
		t.Fatalf("QueueCapacity = %d, want 10000", stats.QueueCapacity)
	}
}

func TestQueryLoggerStatsTracksQueueDrops(t *testing.T) {
	ql := &QueryLogger{entries: make(chan QueryLogEntry, 1)}
	ql.Log(QueryLogEntry{ID: "one"})
	ql.Log(QueryLogEntry{ID: "two"})

	stats := ql.Stats()
	if stats.QueueDepth != 1 {
		t.Fatalf("QueueDepth = %d, want 1", stats.QueueDepth)
	}
	if stats.DroppedFull != 1 {
		t.Fatalf("DroppedFull = %d, want 1", stats.DroppedFull)
	}
}

func TestQueryLoggerCleanupDeletesExpiredRowsInBatches(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE dns_query_logs (id TEXT, created_at TEXT)`); err != nil {
		t.Fatal(err)
	}
	for i := range queryLogCleanupBatchSize + 5 {
		if _, err := db.Exec(`INSERT INTO dns_query_logs (id, created_at) VALUES (?, ?)`, i, "2000-01-01 00:00:00"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO dns_query_logs (id, created_at) VALUES (?, ?)`, "fresh", "2999-01-01 00:00:00"); err != nil {
		t.Fatal(err)
	}

	ql := &QueryLogger{db: db, retentionDays: 1}
	ql.cleanup()

	var remaining int
	if err := db.QueryRow(`SELECT COUNT(*) FROM dns_query_logs`).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 1 {
		t.Fatalf("remaining rows = %d, want 1 fresh row", remaining)
	}
	stats := ql.Stats()
	if stats.CleanupRuns != 1 {
		t.Fatalf("CleanupRuns = %d, want 1", stats.CleanupRuns)
	}
	if stats.CleanupDeleted != int64(queryLogCleanupBatchSize+5) {
		t.Fatalf("CleanupDeleted = %d, want %d", stats.CleanupDeleted, queryLogCleanupBatchSize+5)
	}
	if stats.CleanupFailures != 0 || stats.CleanupTimeouts != 0 {
		t.Fatalf("unexpected cleanup failures: %#v", stats)
	}
}

func TestStreamQueryLogsContextDoesNotNeedPaginationCount(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE dns_query_logs (
		id TEXT, client_ip TEXT, client_port INTEGER, protocol TEXT, query_name TEXT,
		query_type TEXT, response_code TEXT, response_time_ms REAL, upstream TEXT,
		cached BOOLEAN, blocked BOOLEAN, created_at TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO dns_query_logs VALUES
		('1','192.0.2.1',53,'udp','one.example.','A','NOERROR',1.2,'8.8.8.8:53',0,0,'2026-01-01 00:00:00'),
		('2','192.0.2.2',53,'udp','two.example.','A','NOERROR',2.3,'1.1.1.1:53',1,0,'2026-01-02 00:00:00')`); err != nil {
		t.Fatal(err)
	}

	var got []string
	err = StreamQueryLogsContext(context.Background(), db, QueryLogFilters{}, 100, func(entry QueryLogEntry) error {
		got = append(got, entry.ID)
		return nil
	})
	if err != nil {
		t.Fatalf("StreamQueryLogsContext: %v", err)
	}
	if len(got) != 2 || got[0] != "2" || got[1] != "1" {
		t.Fatalf("streamed IDs = %v, want descending timestamps", got)
	}
}

func TestQueryLogPageContextReturnsLookaheadWithoutCount(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE dns_query_logs (
		id TEXT, client_ip TEXT, client_port INTEGER, protocol TEXT, query_name TEXT,
		query_type TEXT, response_code TEXT, response_time_ms REAL, upstream TEXT,
		cached BOOLEAN, blocked BOOLEAN, created_at TEXT)`); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if _, err := db.Exec(`INSERT INTO dns_query_logs VALUES (?, '192.0.2.1', 53, 'udp', ?, 'A', 'NOERROR', 1, '', 0, 0, ?)`,
			i, "entry.example.", "2026-01-01 00:00:0"+string(rune('1'+i))); err != nil {
			t.Fatal(err)
		}
	}

	entries, hasMore, err := QueryLogPageContext(context.Background(), db, QueryLogFilters{}, 1, 2)
	if err != nil {
		t.Fatalf("QueryLogPageContext: %v", err)
	}
	if len(entries) != 2 || !hasMore {
		t.Fatalf("page = %d entries, hasMore=%t; want 2 entries and true", len(entries), hasMore)
	}

	entries, hasMore, err = QueryLogPageContext(context.Background(), db, QueryLogFilters{}, 2, 2)
	if err != nil {
		t.Fatalf("QueryLogPageContext second page: %v", err)
	}
	if len(entries) != 1 || hasMore {
		t.Fatalf("second page = %d entries, hasMore=%t; want 1 entry and false", len(entries), hasMore)
	}
}

func TestQueryLogsContextHonorsCanceledContext(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := QueryLogsContext(ctx, db, QueryLogFilters{}, 1, 10); err == nil {
		t.Fatal("expected canceled context error")
	}
}

func TestLogPageAndStreamPreserveNullableDetails(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE dns_query_logs (
		id TEXT, client_ip TEXT, client_port INTEGER, protocol TEXT, query_name TEXT,
		query_type TEXT, response_code TEXT, response_time_ms REAL, upstream TEXT,
		cached BOOLEAN, blocked BOOLEAN, created_at TEXT);
		INSERT INTO dns_query_logs VALUES
		('full','192.0.2.1',5353,'tcp','edge.example.test','A','SERVFAIL',3.14,'192.0.2.3:53',0,0,'2026-12-29 00:00:03'),
		('partial','192.0.2.1',NULL,NULL,'edge.example.test','A',NULL,NULL,NULL,0,1,'2026-12-29 00:00:02'),
		('local','192.0.2.1',1234,'udp','edge.example.test','A','NOERROR',0,NULL,1,0,'2026-12-29 00:00:01')`); err != nil {
		t.Fatal(err)
	}
	page, more, err := QueryLogPageContext(t.Context(), db, QueryLogFilters{}, 1, 10)
	if err != nil || more || len(page) != 3 {
		t.Fatalf("log page: %+v, more=%t err=%v", page, more, err)
	}
	full, partial, local := page[0], page[1], page[2]
	if full.ClientPort != 5353 || full.Protocol != "tcp" || full.ResponseCode != "SERVFAIL" ||
		!full.ResponseTimeKnown || full.ResponseTimeMs != 3.14 || full.Upstream != "192.0.2.3:53" {
		t.Fatalf("lost response details: %+v", full)
	}
	if partial.ResponseTimeKnown || partial.ClientPort != 0 || partial.Protocol != "" || partial.ResponseCode != "" || partial.Upstream != "" || !partial.Blocked {
		t.Fatalf("unexpected values for missing details: %+v", partial)
	}
	if !local.ResponseTimeKnown || local.ResponseCode != "NOERROR" || local.ResponseTimeMs != 0 || !local.Cached || local.Upstream != "" {
		t.Fatalf("local answer: %+v", local)
	}
	i := 0
	err = StreamQueryLogsContext(t.Context(), db, QueryLogFilters{}, 10, func(entry QueryLogEntry) error {
		if i >= len(page) || entry != page[i] {
			t.Fatalf("stream disagrees with page at %d: %+v", i, entry)
		}
		i++
		return nil
	})
	if err != nil || i != len(page) {
		t.Fatalf("streamed %d rows: %v", i, err)
	}
}
