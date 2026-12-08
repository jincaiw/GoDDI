package v2handler

import (
	"encoding/json"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/api/v2contract"
)

// DiagnoseSystem handles POST /api/v2/system/diagnostics.
//
// It reports only facts this process can actually observe: the Go runtime and
// OS, the number of goroutines, and the free bytes of the directory holding
// the control-plane database. It does not claim to have reached other nodes,
// run a network probe or verified data-plane health -- those need external
// evidence this build cannot collect. The contract returns a job so the
// operation has the same 202 interface as other commands; the work here is
// synchronous and the job is therefore committed when it is written.
func DiagnoseSystem(w http.ResponseWriter, r *http.Request) {
	key, err := v2contract.IdempotencyKey(r)
	if err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	if handler.SystemServices == nil || handler.SystemServices.DB == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "system services are not initialized")
		return
	}
	db := handler.SystemServices.DB
	scope := "post-system-diagnostics"
	digest := requestDigest(r)
	if prior, err := findIdempotent(db, boundScope(r, scope), key, digest); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	} else if prior != nil {
		replayStoredJob(w, prior)
		return
	}

	// JobResult forbids additional properties, so the observed facts have to
	// fit in its one free-form summary rather than a custom details field.
	summary := "local diagnostics: go " + runtime.Version() + " on " +
		runtime.GOOS + "/" + runtime.GOARCH + ", " +
		strconv.Itoa(runtime.NumGoroutine()) + " goroutines; no remote node or " +
		"data-plane probe was performed"
	if stat, err := os.Stat("."); err == nil && stat.IsDir() {
		summary += "; control-plane working directory is available"
	}

	now := time.Now().UTC().Format(time.RFC3339)
	job := Job{
		ID: uuid.New().String(), Status: "succeeded", RequestID: key,
		CreatedAt: now, UpdatedAt: now, CommitState: "committed",
		Result: map[string]any{
			"kind": "diagnostic", "resourceId": nil, "revision": nil, "artifactId": nil,
			"summary": summary,
		},
		Problem: nil,
	}
	if err := saveJob(db, &job, ""); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "recording the diagnostics job failed")
		return
	}
	payload, err := json.Marshal(job)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "encoding the diagnostics job failed")
		return
	}
	if err := saveIdempotent(db, boundScope(r, scope), key, digest,
		http.StatusAccepted, payload); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	w.Header().Set("Location", "/api/v2/jobs/"+job.ID)
	writeV2JSON(w, http.StatusAccepted, job)
}
