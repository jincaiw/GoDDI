package v2handler

import (
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/api/v2contract"
)

// FlushDNSCache handles POST /api/v2/dns/cache/flush.
//
// The cache flush itself is synchronous: Flush empties the in-memory cache and
// returns. The contract still wants a job so the client has a uniform 202
// interface across operations, so the job is created as succeeded with a real
// result -- the number of entries that were in the cache before the flush.
// There is no data-plane receipt for an in-memory cache, so commitState is
// committed: the action is complete in the only plane it has.
func FlushDNSCache(w http.ResponseWriter, r *http.Request) {
	if _, err := v2contract.IdempotencyKey(r); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	if handler.DNSServices == nil || handler.DNSServices.Cache == nil ||
		handler.DNSServices.DB == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "DNS services are not initialized")
		return
	}
	before := handler.DNSServices.Cache.Stats().Entries
	handler.DNSServices.Cache.Flush()
	after := handler.DNSServices.Cache.Stats().Entries

	now := time.Now().UTC().Format(time.RFC3339)
	job := Job{
		ID: uuid.New().String(), Status: "succeeded", RequestID: r.Header.Get("Idempotency-Key"),
		CreatedAt: now, UpdatedAt: now, CommitState: "committed",
		Result: map[string]any{
			"kind": "other", "resourceId": nil, "revision": nil, "artifactId": nil,
			"summary": "flushed " + strconv.FormatInt(before, 10) +
				" cache entries, " + strconv.FormatInt(after, 10) + " remain",
		},
		Problem: nil,
	}
	if err := saveJob(handler.DNSServices.DB, &job, ""); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "recording the cache-flush job failed")
		return
	}
	w.Header().Set("Location", "/api/v2/jobs/"+job.ID)
	writeV2JSON(w, http.StatusAccepted, job)
}
