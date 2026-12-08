package v2handler_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/api/v2handler"
	"github.com/jincaiw/GoDDI/internal/dns/cache"
)

// A retry with the same key must not flush the cache a second time. The second
// call replays the first job, including its Location.
func TestFlushDNSCacheReplaysAnIdenticalRetry(t *testing.T) {
	db := newControlServices(t)
	c := cache.New(cache.Config{MaxEntries: 100, MinTTL: 1, MaxTTL: 300})
	prev := handler.DNSServices
	handler.DNSServices = &handler.DNSServiceContainer{DB: db, Cache: c}
	t.Cleanup(func() { handler.DNSServices = prev })

	call := func() *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/api/v2/dns/cache/flush", nil)
		r.Header.Set("Idempotency-Key", "idem-key-flush-replay-001")
		rec := httptest.NewRecorder()
		v2handler.FlushDNSCache(rec, r)
		return rec
	}
	first := call()
	if first.Code != http.StatusAccepted {
		t.Fatalf("first status = %d", first.Code)
	}
	second := call()
	if second.Code != http.StatusAccepted {
		t.Fatalf("replay status = %d", second.Code)
	}
	if second.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatal("an identical retry was not marked as replayed")
	}
	if second.Header().Get("Location") != first.Header().Get("Location") {
		t.Fatalf("replay Location = %q, want %q",
			second.Header().Get("Location"), first.Header().Get("Location"))
	}
	var a, b v2handler.Job
	_ = json.Unmarshal(first.Body.Bytes(), &a)
	_ = json.Unmarshal(second.Body.Bytes(), &b)
	if a.ID != b.ID {
		t.Fatalf("replay created a new job: %s vs %s", a.ID, b.ID)
	}
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM v2_jobs`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("jobs = %d, want 1", count)
	}
}

// A key reused with a different request is a conflict, not a replay.
func TestFlushDNSCacheRefusesAConflictingKey(t *testing.T) {
	db := newControlServices(t)
	c := cache.New(cache.Config{MaxEntries: 100, MinTTL: 1, MaxTTL: 300})
	prev := handler.DNSServices
	handler.DNSServices = &handler.DNSServiceContainer{DB: db, Cache: c}
	t.Cleanup(func() { handler.DNSServices = prev })

	call := func(query string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/api/v2/dns/cache/flush?"+query, nil)
		r.Header.Set("Idempotency-Key", "idem-key-flush-conflict-001")
		rec := httptest.NewRecorder()
		v2handler.FlushDNSCache(rec, r)
		return rec
	}
	if first := call("source=a"); first.Code != http.StatusAccepted {
		t.Fatalf("first status = %d", first.Code)
	}
	conflict := call("source=b")
	if conflict.Code != http.StatusConflict {
		t.Fatalf("conflict status = %d, want 409; body = %s", conflict.Code, conflict.Body.String())
	}
	var problem struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(conflict.Body.Bytes(), &problem)
	if problem.Code != "IDEMPOTENCY_CONFLICT" {
		t.Fatalf("code = %q", problem.Code)
	}
}
