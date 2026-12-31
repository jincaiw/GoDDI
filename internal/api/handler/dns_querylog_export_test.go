package handler

import (
	"database/sql"
	"encoding/csv"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jincaiw/GoDDI/internal/config"
	_ "modernc.org/sqlite"
)

func seedQueryLogDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`
		CREATE TABLE dns_query_logs (
			id TEXT PRIMARY KEY, client_ip TEXT, client_port INTEGER, protocol TEXT,
			query_name TEXT, query_type TEXT, response_code TEXT, response_time_ms REAL,
			upstream TEXT, cached BOOLEAN, blocked BOOLEAN, created_at DATETIME
		);
		INSERT INTO dns_query_logs VALUES
			('q1','192.0.2.137',53000,'udp','www.example.test.','A','NOERROR',1.5,'',0,0,'2026-01-01 00:00:00')`); err != nil {
		t.Fatal(err)
	}
	return db
}

// T017: a download leaves the process, so the identifying fields are redacted.
// An operator can still tell which subnet asked and which name resolved.
func TestTheExportRedactsTheIdentifyingFields(t *testing.T) {
	db := seedQueryLogDB(t)
	previous := DNSServices
	DNSServices = &DNSServiceContainer{DB: db, Config: &config.Config{}}
	defer func() { DNSServices = previous }()

	rec := httptest.NewRecorder()
	ExportDNSQueryLogs(rec, httptest.NewRequest(http.MethodGet, "/api/v1/logs/dns/export", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	rows, err := csv.NewReader(strings.NewReader(rec.Body.String())).ReadAll()
	if err != nil {
		t.Fatalf("parse csv: %v", err)
	}
	if len(rows) < 2 {
		t.Fatalf("csv rows = %d, want a header and a record", len(rows))
	}
	body := rec.Body.String()
	if strings.Contains(body, "192.0.2.137") {
		t.Fatal("the export carried the full client address")
	}
	if strings.Contains(body, "53000") {
		t.Fatal("the export carried the client port")
	}
	if len(rows[1]) != len(rows[0]) || rows[1][3] != "udp" || rows[1][6] != "NOERROR" || rows[1][7] != "1.5" {
		t.Fatalf("redaction lost non-identifying response details: %v", rows[1])
	}
	// The subnet and the name survive: that is what makes the log useful.
	if !strings.Contains(body, "192.0.2.0") {
		t.Fatalf("the export lost the client subnet:\n%s", body)
	}
	if !strings.Contains(body, "www.example.test.") {
		t.Fatal("the export lost the queried name")
	}
}

func TestLogExportDistinguishesUnknownAndZeroTime(t *testing.T) {
	db := seedQueryLogDB(t)
	previous := DNSServices
	DNSServices = &DNSServiceContainer{DB: db, Config: &config.Config{}}
	defer func() { DNSServices = previous }()
	for _, sample := range []struct {
		latency any
		want    string
	}{{nil, ""}, {0, "0"}} {
		if _, err := db.Exec("UPDATE dns_query_logs SET response_time_ms=?", sample.latency); err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		ExportDNSQueryLogs(rec, httptest.NewRequest(http.MethodGet, "/api/v1/logs/dns/export", nil))
		rows, err := csv.NewReader(strings.NewReader(rec.Body.String())).ReadAll()
		if err != nil || len(rows) != 2 || len(rows[1]) < 8 || rows[1][7] != sample.want {
			t.Fatalf("latency %v: %v, %v", sample.latency, rows, err)
		}
	}
}

// An operator who has decided the full log is acceptable on their network can
// ask for it explicitly. The default must not be the permissive one.
func TestTheFullLogIsOptIn(t *testing.T) {
	db := seedQueryLogDB(t)
	previous := DNSServices
	DNSServices = &DNSServiceContainer{DB: db, Config: &config.Config{}}
	defer func() { DNSServices = previous }()

	rec := httptest.NewRecorder()
	ExportDNSQueryLogs(rec, httptest.NewRequest(http.MethodGet, "/api/v1/logs/dns/export?redact=false", nil))
	if !strings.Contains(rec.Body.String(), "192.0.2.137,53000,udp") {
		t.Fatal("redact=false did not return the full client address, port and protocol")
	}
}
