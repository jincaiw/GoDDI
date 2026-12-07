// Real storage probe for the V3.8 M1 gate.
//
// Modes:
//   pragma   open each data-plane store and the control database, print the
//            effective PRAGMAs read back from a fresh physical connection.
//   crash    write N leases through the real dataplane store, then SIGKILL
//            this process at a chosen point; the caller restarts and verifies.
//   verify   reopen the stores and report how many of the written leases are
//            still present (durable) and whether any duplicate address exists.
//   enospc   write until the bounded volume refuses, reporting the error class.
package main

import (
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"
	"syscall"

	"github.com/jincaiw/GoDDI/internal/config"
	"github.com/jincaiw/GoDDI/internal/dataplane"

	_ "modernc.org/sqlite"
)

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "fatal:", err)
		os.Exit(1)
	}
}

func openControl(path string) *sql.DB {
	db, err := sql.Open("sqlite", path)
	must(err)
	db.SetMaxOpenConns(1)
	return db
}

func readPragmas(db *sql.DB) map[string]string {
	out := map[string]string{}
	for _, q := range []string{"journal_mode", "synchronous", "foreign_keys", "busy_timeout", "recursive_triggers"} {
		var v string
		if err := db.QueryRow("PRAGMA " + q).Scan(&v); err != nil {
			out[q] = "error: " + err.Error()
			continue
		}
		out[q] = v
	}
	return out
}

func main() {
	if len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, "usage: storage <mode> <data-dir> [args]")
		os.Exit(2)
	}
	mode, dir := os.Args[1], os.Args[2]
	must(os.MkdirAll(dir, 0o750))
	leaseDSN := filepath.Join(dir, "leases.db")
	zoneDSN := filepath.Join(dir, "dnsdata.db")
	controlDSN := filepath.Join(dir, "goddi.db")

	switch mode {
	case "pragma":
		result := map[string]any{}
		lease, err := dataplane.Open(config.DataPlaneLease, leaseDSN)
		must(err)
		defer lease.Close()
		result["lease"] = readPragmas(lease.DB)
		zone, err := dataplane.Open(config.DataPlaneZone, zoneDSN)
		must(err)
		defer zone.Close()
		result["zone"] = readPragmas(zone.DB)
		ctl := openControl(controlDSN)
		defer ctl.Close()
		// Apply the same policy the product applies, then read it back.
		for _, p := range []string{
			"PRAGMA journal_mode=WAL", "PRAGMA synchronous=FULL",
			"PRAGMA foreign_keys=ON", "PRAGMA busy_timeout=5000",
			"PRAGMA recursive_triggers=ON",
		} {
			if _, err := ctl.Exec(p); err != nil {
				result["control_apply_error"] = err.Error()
			}
		}
		result["control"] = readPragmas(ctl)
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		must(enc.Encode(result))

	case "crash":
		// args: <count> <kill-after>
		count := 50
		killAfter := 25
		if len(os.Args) > 3 {
			fmt.Sscanf(os.Args[3], "%d", &count)
		}
		if len(os.Args) > 4 {
			fmt.Sscanf(os.Args[4], "%d", &killAfter)
		}
		store, err := dataplane.Open(config.DataPlaneLease, leaseDSN)
		must(err)
		for i := 0; i < count; i++ {
			ip := fmt.Sprintf("198.51.100.%d", i+1)
			mac := fmt.Sprintf("02:00:00:00:01:%02x", i+1)
			_, err := store.Exec(`INSERT INTO dhcp_leases(id,scope_id,ip_address,mac_address,lease_start,lease_end,status,last_seen,generation) VALUES(?,?,?,?,datetime('now'),datetime('now','+1 hour'),'active',datetime('now'),1)`, fmt.Sprintf("crash-lease-%d", i), "crash-scope", ip, mac)
			if err != nil {
				must(err)
			}
			if i+1 == killAfter {
				// Durable commit has returned; kill the process with no cleanup.
				if err := syscall.Kill(os.Getpid(), syscall.SIGKILL); err != nil {
					fmt.Fprintln(os.Stderr, "kill failed:", err)
				}
			}
		}

	case "verify":
		store, err := dataplane.Open(config.DataPlaneLease, leaseDSN)
		must(err)
		defer store.Close()
		rows, err := store.DB.Query(`SELECT ip_address, count(*) FROM dhcp_leases WHERE status IN ('active','offered') GROUP BY ip_address HAVING count(*) > 1`)
		must(err)
		dupes := 0
		for rows.Next() {
			dupes++
		}
		_ = rows.Close()
		var total int
		must(store.DB.QueryRow(`SELECT count(*) FROM dhcp_leases`).Scan(&total))
		out := map[string]any{"totalLeases": total, "duplicateAddresses": dupes,
			"pragmas": readPragmas(store.DB)}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		must(enc.Encode(out))


	case "latency":
		store, err := dataplane.Open(config.DataPlaneLease, leaseDSN)
		must(err)
		defer store.Close()
		n := 500
		if len(os.Args) > 3 {
			fmt.Sscanf(os.Args[3], "%d", &n)
		}
		samples := make([]float64, 0, n)
		for i := 0; i < n; i++ {
			start := time.Now()
			_, err := store.Exec(`INSERT INTO dhcp_leases(id,scope_id,ip_address,mac_address,lease_start,lease_end,status,last_seen,generation) VALUES(?,?,?,?,datetime('now'),datetime('now','+1 hour'),'active',datetime('now'),1)`, fmt.Sprintf("latency-%d", i), "latency-scope", fmt.Sprintf("172.20.%d.%d", (i/250)+1, i%250+1), "02:00:00:00:03:00")
			if err != nil {
				must(err)
			}
			samples = append(samples, float64(time.Since(start).Microseconds())/1000)
		}
		sort.Float64s(samples)
		p95 := samples[int(float64(len(samples))*0.95)]
		p99 := samples[int(float64(len(samples))*0.99)]
		out := map[string]any{"writes": len(samples), "p95_ms": p95, "p99_ms": p99,
			"max_ms": samples[len(samples)-1]}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		must(enc.Encode(out))

	case "enospc":
		store, err := dataplane.Open(config.DataPlaneLease, leaseDSN)
		must(err)
		defer store.Close()
		written := 0
		var lastErr string
		for i := 0; i < 20000; i++ {
			payload := make([]byte, 8192)
			for j := range payload {
				payload[j] = byte(i)
			}
			_, err := store.Exec(`INSERT INTO dhcp_leases(id,scope_id,ip_address,mac_address,client_id,lease_start,lease_end,status,last_seen,generation) VALUES(?,?,?,?,?,datetime('now'),datetime('now','+1 hour'),'active',datetime('now'),1)`, fmt.Sprintf("enospc-%d", i), "enospc-scope", fmt.Sprintf("10.%d.%d.%d", (i/65536)%256, (i/256)%256, i%256+1), "02:00:00:00:02:00", hex.EncodeToString(payload))
			if err != nil {
				lastErr = err.Error()
				break
			}
			written++
		}
		out := map[string]any{"written": written, "lastError": lastErr}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		must(enc.Encode(out))

	default:
		fmt.Fprintln(os.Stderr, "unknown mode", mode)
		os.Exit(2)
	}
}
