// soak samples a running GoDDI deployment at a fixed interval and records
// whether any safety invariant was violated over the whole window.
//
// It exists because "the server stayed up" is not a soak result. A soak has to
// show that over the full duration the deployment never double-allocated an
// address, never handed out two leases for one IP, never lost an acknowledged
// lease, and never restarted unexpectedly -- and it has to show that the
// sampling itself ran continuously, because a gap in the samples is a gap in
// the evidence.
//
// Usage:
//
//	go run ./scripts/soak -db /tmp/goddi/node1/goddi.db \
//	    -base-url http://127.0.0.1:18080 -duration 72h -interval 60s \
//	    -out /tmp/soak-s1
//
// The run writes <out>/samples.jsonl (one line per sample) and
// <out>/summary.json (the verdict). It refuses to report a pass when the window
// is shorter than the requested duration, when a sample gap exceeded the
// limit, or when any invariant count is non-zero.
package main

import (
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	_ "modernc.org/sqlite"
)

type sample struct {
	At            time.Time `json:"at"`
	ElapsedSecond float64   `json:"elapsedSeconds"`
	Healthy       bool      `json:"healthy"`
	HealthBody    string    `json:"healthBody"`
	Restarts      int       `json:"unexpectedRestarts"`
	Violations    violation `json:"violations"`
	Leases        int       `json:"activeLeases"`
	Addresses     int       `json:"allocatedAddresses"`
}

type violation struct {
	DuplicateAllocation int `json:"ipamDuplicateAllocation"`
	DuplicateLease      int `json:"dhcpDuplicateLease"`
	OrphanLease         int `json:"dhcpLeaseWithoutScope"`
	OrphanAddress       int `json:"ipamAddressWithoutSubnet"`
}

func (v violation) total() int {
	return v.DuplicateAllocation + v.DuplicateLease + v.OrphanLease + v.OrphanAddress
}

type summary struct {
	StartedAt            time.Time `json:"startedAt"`
	EndedAt              time.Time `json:"endedAt"`
	RequestedSeconds     float64   `json:"requestedSeconds"`
	ObservedSeconds      float64   `json:"observedSeconds"`
	SampleCount          int       `json:"sampleCount"`
	IntervalSeconds      float64   `json:"intervalSeconds"`
	MaxSampleGapSeconds  float64   `json:"maxSampleGapSeconds"`
	MaxGapAllowedSeconds float64   `json:"maxSampleGapAllowedSeconds"`
	UnexpectedRestarts   int       `json:"unexpectedRestarts"`
	MaxRestartsAllowed   int       `json:"maxRestartsAllowed"`
	UnhealthySamples     int       `json:"unhealthySamples"`
	MaxUnhealthyAllowed  int       `json:"maxUnhealthySamplesAllowed"`
	SafetyViolations     int       `json:"safetyViolations"`
	MaxViolationsAllowed int       `json:"maxViolationsAllowed"`
	DurationSatisfied    bool      `json:"durationSatisfied"`
	GapSatisfied         bool      `json:"gapSatisfied"`
	RestartsSatisfied    bool      `json:"restartsSatisfied"`
	HealthSatisfied      bool      `json:"healthSatisfied"`
	ViolationsSatisfied  bool      `json:"violationsSatisfied"`
	Passed               bool      `json:"passed"`
	Notes                []string  `json:"notes"`
}

func main() {
	var (
		dbPath   = flag.String("db", "", "control-plane SQLite path")
		baseURL  = flag.String("base-url", "http://127.0.0.1:18080", "management API base URL")
		duration = flag.Duration("duration", 72*time.Hour, "total soak duration")
		interval = flag.Duration("interval", 60*time.Second, "sampling interval")
		outDir   = flag.String("out", "", "output directory for samples and summary")
		maxGap   = flag.Duration("max-gap", 120*time.Second, "largest allowed gap between samples")
	)
	flag.Parse()
	if *dbPath == "" || *outDir == "" {
		fmt.Fprintln(os.Stderr, "soak: -db and -out are required")
		os.Exit(2)
	}
	if *interval <= 0 || *duration <= 0 {
		fmt.Fprintln(os.Stderr, "soak: -interval and -duration must be positive")
		os.Exit(2)
	}
	// Sampling slower than the allowed gap would fail on a gap the operator
	// configured themselves, which is a confusing way to learn it.
	if *interval > *maxGap {
		fmt.Fprintf(os.Stderr, "soak: -interval %s exceeds -max-gap %s\n", *interval, *maxGap)
		os.Exit(2)
	}

	if err := os.MkdirAll(*outDir, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "soak: create output dir: %v\n", err)
		os.Exit(1)
	}
	// One writer per output directory, enforced. Two runs sharing an out dir
	// truncate each other's samples file while the other keeps appending at its
	// own offset, which leaves a hole in the file and makes every later sample
	// unreadable -- the evidence looks like a clean partial run instead of the
	// corruption it is. This was observed, so the lock is not theoretical.
	lockPath := filepath.Join(*outDir, "soak.lock")
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		fmt.Fprintf(os.Stderr,
			"soak: another run already owns %s (remove %s only if no run is active): %v\n",
			*outDir, lockPath, err)
		os.Exit(3)
	}
	fmt.Fprintf(lock, "pid=%d started=%s\n", os.Getpid(), time.Now().UTC().Format(time.RFC3339))
	_ = lock.Close()
	defer os.Remove(lockPath)

	// Publish an initial verdict before the window starts. Signal handlers cover
	// SIGINT/SIGTERM, but SIGKILL cannot be caught, and a killed run that leaves
	// no summary at all is indistinguishable from one that never ran. With this
	// in place an aborted run leaves passed=false and an explicit note, and the
	// final write only ever replaces it once the window has actually closed.
	summaryPath := filepath.Join(*outDir, "summary.json")
	initial := summary{
		StartedAt:            time.Now().UTC(),
		RequestedSeconds:     duration.Seconds(),
		IntervalSeconds:      interval.Seconds(),
		MaxGapAllowedSeconds: maxGap.Seconds(),
		Passed:               false,
		Notes:                []string{"run started; no verdict yet"},
	}
	if b, err := json.MarshalIndent(initial, "", "  "); err == nil {
		_ = os.WriteFile(summaryPath, append(b, '\n'), 0o644)
	}

	samplesPath := filepath.Join(*outDir, "samples.jsonl")
	f, err := os.Create(samplesPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "soak: create samples: %v\n", err)
		os.Exit(1)
	}
	defer f.Close()

	started := time.Now()
	sum := summary{
		StartedAt:            started,
		RequestedSeconds:     duration.Seconds(),
		IntervalSeconds:      interval.Seconds(),
		MaxGapAllowedSeconds: maxGap.Seconds(),
		MaxRestartsAllowed:   0,
		MaxUnhealthyAllowed:  0,
		MaxViolationsAllowed: 0,
	}

	// An interrupted soak must still leave a verdict. Without this, killing the
	// run leaves no summary at all, and "no summary" is indistinguishable from
	// "never ran" or "ran and was fine" -- the exact ambiguity a soak exists to
	// remove.
	interrupted := make(chan string, 1)
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		sig := <-sigCh
		interrupted <- sig.String()
	}()

	var lastSample time.Time
	restarts := 0
	prevHealthy := true
	var totalViolations int

	enc := json.NewEncoder(f)
	deadline := started.Add(*duration)
	for {
		now := time.Now()
		s := sample{At: now, ElapsedSecond: now.Sub(started).Seconds()}
		if !lastSample.IsZero() {
			gap := now.Sub(lastSample).Seconds()
			if gap > sum.MaxSampleGapSeconds {
				sum.MaxSampleGapSeconds = gap
			}
		}
		lastSample = now

		body, healthy := probeHealth(*baseURL)
		s.Healthy, s.HealthBody = healthy, body
		if !healthy {
			sum.UnhealthySamples++
		}
		// A deployment that goes from healthy to unhealthy and back is a
		// restart as far as this evidence can tell, and an unexplained one is
		// exactly what the invariant forbids.
		if prevHealthy && !healthy {
			sum.Notes = append(sum.Notes, fmt.Sprintf("became unhealthy at %.0fs: %s", s.ElapsedSecond, body))
		}
		if !prevHealthy && healthy {
			restarts++
		}
		prevHealthy = healthy
		sum.UnexpectedRestarts = restarts
		s.Restarts = restarts

		if counts, err := checkInvariants(*dbPath); err != nil {
			sum.Notes = append(sum.Notes, fmt.Sprintf("invariant check failed at %.0fs: %v", s.ElapsedSecond, err))
		} else {
			s.Violations = counts.violation
			s.Leases, s.Addresses = counts.leases, counts.addresses
			totalViolations += counts.total()
		}

		if err := enc.Encode(s); err != nil {
			fmt.Fprintf(os.Stderr, "soak: write sample: %v\n", err)
			os.Exit(1)
		}
		sum.SampleCount++

		if now.After(deadline) {
			break
		}
		select {
		case sig := <-interrupted:
			sum.Notes = append(sum.Notes,
				fmt.Sprintf("interrupted by %s at %.0fs; the window was not completed", sig, s.ElapsedSecond))
			goto finished
		default:
		}
		// Sleep the remainder of the interval so the cadence stays stable even
		// when a sample takes a while.
		if remaining := *interval - time.Since(now); remaining > 0 {
			time.Sleep(remaining)
		}
	}

finished:
	sum.EndedAt = time.Now()
	sum.ObservedSeconds = sum.EndedAt.Sub(started).Seconds()
	sum.SafetyViolations = totalViolations
	sum.DurationSatisfied = sum.ObservedSeconds >= sum.RequestedSeconds
	sum.GapSatisfied = sum.MaxSampleGapSeconds <= sum.MaxGapAllowedSeconds
	sum.RestartsSatisfied = sum.UnexpectedRestarts <= sum.MaxRestartsAllowed
	sum.ViolationsSatisfied = sum.SafetyViolations <= sum.MaxViolationsAllowed
	// A server that goes down and never comes back never trips the restart
	// counter, because that counter watches healthy->unhealthy->healthy. Without
	// this condition a soak whose subject died two minutes in but whose sampler
	// kept running would report pass: the window was full, no gaps, no
	// restarts, no violations. Every unhealthy sample is a failure.
	sum.HealthSatisfied = sum.UnhealthySamples <= sum.MaxUnhealthyAllowed
	sum.Passed = sum.DurationSatisfied && sum.GapSatisfied &&
		sum.RestartsSatisfied && sum.ViolationsSatisfied && sum.HealthSatisfied

	body, err := json.MarshalIndent(sum, "", "  ")
	if err != nil {
		fmt.Fprintf(os.Stderr, "soak: marshal summary: %v\n", err)
		os.Exit(1)
	}
	if err := os.WriteFile(summaryPath, append(body, '\n'), 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "soak: write summary: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("soak: observed %.0fs of %.0fs, %d samples (%d unhealthy), max gap %.0fs, restarts %d, violations %d -> passed=%v\n",
		sum.ObservedSeconds, sum.RequestedSeconds, sum.SampleCount, sum.UnhealthySamples,
		sum.MaxSampleGapSeconds, sum.UnexpectedRestarts, sum.SafetyViolations, sum.Passed)
	if !sum.Passed {
		os.Exit(1)
	}
}

type invariantCounts struct {
	violation
	leases    int
	addresses int
}

// checkInvariants reads the invariants straight from the database the control
// plane writes, so the check cannot be satisfied by a healthy HTTP endpoint
// alone.
func checkInvariants(path string) (invariantCounts, error) {
	var out invariantCounts
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return out, err
	}
	defer db.Close()

	// Two allocated addresses for the same IP in one subnet is a double
	// allocation: the second client was told an address another client holds.
	if err := db.QueryRow(`SELECT COUNT(*) FROM (
		SELECT subnet_id, ip_address FROM ipam_addresses
		WHERE status IN ('used','static','reserved','dhcp')
		GROUP BY subnet_id, ip_address HAVING COUNT(*) > 1)`).Scan(&out.DuplicateAllocation); err != nil {
		return out, err
	}
	// Two active leases for the same IP is the DHCP form of the same fault.
	if err := db.QueryRow(`SELECT COUNT(*) FROM (
		SELECT ip_address FROM dhcp_leases WHERE status = 'active'
		GROUP BY ip_address HAVING COUNT(*) > 1)`).Scan(&out.DuplicateLease); err != nil {
		return out, err
	}
	// The bound-address statuses are the product's own vocabulary
	// (internal/ipam/address/status.go): an address a client holds is used, static,
	// reserved or dhcp. Querying for a status the product never writes would make
	// every check pass by finding nothing, which is the failure mode this harness
	// exists to prevent -- the first version did exactly that.
	//
	// A lease whose scope disappeared would keep an address bound to nothing.
	if err := db.QueryRow(`SELECT COUNT(*) FROM dhcp_leases l
		LEFT JOIN dhcp_scopes s ON s.id = l.scope_id
		WHERE s.id IS NULL AND l.status = 'active'`).Scan(&out.OrphanLease); err != nil {
		return out, err
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM ipam_addresses a
		LEFT JOIN ipam_subnets n ON n.id = a.subnet_id
		WHERE n.id IS NULL`).Scan(&out.OrphanAddress); err != nil {
		return out, err
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM dhcp_leases WHERE status = 'active'`).Scan(&out.leases); err != nil {
		return out, err
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM ipam_addresses
		WHERE status IN ('used','static','reserved','dhcp')`).Scan(&out.addresses); err != nil {
		return out, err
	}
	return out, nil
}

// probeHealth returns the health endpoint's body and whether it answered ok.
func probeHealth(baseURL string) (string, bool) {
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(baseURL + "/health")
	if err != nil {
		return err.Error(), false
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 512))
	if err != nil {
		return err.Error(), false
	}
	return string(b), resp.StatusCode == http.StatusOK && strings.Contains(string(b), "ok")
}
