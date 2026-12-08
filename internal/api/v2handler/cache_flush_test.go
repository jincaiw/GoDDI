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

// A cache flush is synchronous, so the returned job is succeeded with a real
// result. The cache really has to be empty afterwards.
func TestFlushDNSCacheEmptiesTheCacheAndReportsIt(t *testing.T) {
	db := newControlServices(t)
	c := cache.New(cache.Config{MaxEntries: 100, MinTTL: 1, MaxTTL: 300})
	previous := handler.DNSServices
	handler.DNSServices = &handler.DNSServiceContainer{DB: db, Cache: c}
	t.Cleanup(func() { handler.DNSServices = previous })

	r := httptest.NewRequest(http.MethodPost, "/api/v2/dns/cache/flush", nil)
	r.Header.Set("Idempotency-Key", "idem-key-cache-flush-001")
	rec := httptest.NewRecorder()
	v2handler.FlushDNSCache(rec, r)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Location") == "" {
		t.Fatal("no Location for the job")
	}
	var job v2handler.Job
	if err := json.Unmarshal(rec.Body.Bytes(), &job); err != nil {
		t.Fatal(err)
	}

	dumpResponse(t, "postDnsCacheFlush", rec.Body.Bytes())
	if job.Status != "succeeded" || job.CommitState != "committed" {
		t.Fatalf("job = %+v, want succeeded/committed", job)
	}
	if job.Result == nil {
		t.Fatal("a succeeded job has no result")
	}
	result, ok := job.Result.(map[string]any)
	if !ok {
		t.Fatalf("result = %+v", job.Result)
	}
	if result["kind"] != "other" {
		t.Fatalf("result.kind = %v", result["kind"])
	}
	summary, _ := result["summary"].(string)
	if summary == "" {
		t.Fatalf("result.summary = %v", result["summary"])
	}
	if n := c.Stats().Entries; n != 0 {
		t.Fatalf("cache still has %d entries after flush", n)
	}
}

// No idempotency key is refused before anything is flushed.
func TestFlushDNSCacheRequiresAnIdempotencyKey(t *testing.T) {
	db := newControlServices(t)
	c := cache.New(cache.Config{MaxEntries: 100, MinTTL: 1, MaxTTL: 300})
	previous := handler.DNSServices
	handler.DNSServices = &handler.DNSServiceContainer{DB: db, Cache: c}
	t.Cleanup(func() { handler.DNSServices = previous })

	rec := httptest.NewRecorder()
	v2handler.FlushDNSCache(rec, httptest.NewRequest(http.MethodPost,
		"/api/v2/dns/cache/flush", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}
