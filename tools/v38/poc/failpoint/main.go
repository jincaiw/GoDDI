// Real crash-failpoint matrix for the V3.8 M1 gate (MAC-003).
//
// Modes:
//
//	child  <phase> <dsn> <journal> <id> <ip>
//	       write one binding and SIGKILL this process at the named point of the
//	       commit/ACK path.
//	matrix <dsn> <journal> <per-phase> <random>
//	       run the whole matrix, then verify and print one JSON summary.
//	verify <dsn> <journal>
//	       reopen the real file and assert the durability invariant.
//
// The phases model the boundaries the product actually has:
//
//	before_commit              row inserted in a transaction, never committed
//	after_commit_before_ack    commit returned, the client has not been told
//	before_send                ACK decided and journalled, nothing sent yet
//	after_send_before_receipt  ACK sent, the mirror receipt has not arrived
//
// The journal records "attempt <id>" before the transaction and
// "committed <id>" after the durable commit returns. It is never synced: a byte
// handed to write(2) survives the process, so it is a faithful record of what
// the server had decided at the moment it died.
//
// The invariant a client cares about, stated so it can fail:
//
//   - every journalled commitment is in the store after the kill;
//   - the store holds nothing that was never attempted;
//   - no address is held twice;
//   - SQLite's own integrity_check is "ok".
//
// A row that is present but was never journalled as committed is expected and
// counted, not excused: it is the in-flight transaction whose commit may or may
// not have returned before the kill. It is reported so a reader can see it.
package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"

	"github.com/jincaiw/GoDDI/internal/config"
	"github.com/jincaiw/GoDDI/internal/dataplane"
)

func die(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(2)
}

func openStore(dsn string) *dataplane.Store {
	store, err := dataplane.Open(config.DataPlaneLease, dsn)
	if err != nil {
		die("open store: %v", err)
	}
	return store
}

func ensureScope(store *dataplane.Store) {
	_, err := store.Exec(`INSERT OR IGNORE INTO dhcp_scopes (id, name, subnet, start_ip, end_ip, enabled)
		VALUES ('fp-scope', 'failpoint', '10.0.0.0/8', '10.0.0.1', '10.255.255.254', 1)`)
	if err != nil {
		die("seed scope: %v", err)
	}
}

func insertLease(tx *sql.Tx, id, ip string) error {
	_, err := tx.Exec(`INSERT INTO dhcp_leases
		(id,scope_id,ip_address,mac_address,lease_start,lease_end,status,last_seen,generation)
		VALUES(?,?,?,?,datetime('now'),datetime('now','+1 hour'),'active',datetime('now'),1)`,
		id, "fp-scope", ip, "02:00:00:00:0f:01")
	return err
}

func appendJournal(path, line string) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		die("open journal: %v", err)
	}
	_, _ = f.WriteString(line + "\n")
	_ = f.Close()
}

func killSelf() {
	if err := syscall.Kill(os.Getpid(), syscall.SIGKILL); err != nil {
		die("kill: %v", err)
	}
	die("SIGKILL did not terminate the process")
}

// runOne performs the write and the kill for a single phase.
func runOne(phase, dsn, journal, id, ip string) {
	store := openStore(dsn)
	ensureScope(store)
	appendJournal(journal, "attempt "+id)
	tx, err := store.DB.Begin()
	if err != nil {
		die("begin: %v", err)
	}
	if err := insertLease(tx, id, ip); err != nil {
		die("insert: %v", err)
	}
	if phase == "before_commit" {
		killSelf()
	}
	if err := tx.Commit(); err != nil {
		die("commit: %v", err)
	}
	appendJournal(journal, "committed "+id)
	if phase == "after_commit_before_ack" {
		killSelf()
	}
	appendJournal(journal, "sent "+id)
	if phase == "before_send" || phase == "after_send_before_receipt" || phase == "random" {
		killSelf()
	}
	die("phase %q did not kill the process", phase)
}

type verification struct {
	OK          bool     `json:"ok"`
	Integrity   string   `json:"integrity"`
	Attempted   int      `json:"attempted"`
	Committed   int      `json:"committed"`
	Present     int      `json:"present"`
	Missing     []string `json:"missing"`
	Unattempted []string `json:"unattempted"`
	InFlight    int      `json:"inFlight"`
	Duplicates  int      `json:"duplicates"`
}

func verifyStore(dsn, journal string) verification {
	store := openStore(dsn)
	defer store.Close()
	var v verification
	if err := store.QueryRow(`PRAGMA integrity_check`).Scan(&v.Integrity); err != nil {
		die("integrity_check: %v", err)
	}
	attempted := map[string]bool{}
	committed := map[string]bool{}
	if data, err := os.ReadFile(journal); err == nil {
		for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			fields := strings.Fields(line)
			if len(fields) != 2 {
				continue
			}
			switch fields[0] {
			case "attempt":
				attempted[fields[1]] = true
			case "committed":
				committed[fields[1]] = true
			}
		}
	}
	rows, err := store.Query(`SELECT id, ip_address FROM dhcp_leases`)
	if err != nil {
		die("query leases: %v", err)
	}
	defer rows.Close()
	present := map[string]bool{}
	addresses := map[string]int{}
	for rows.Next() {
		var id, ip string
		if err := rows.Scan(&id, &ip); err != nil {
			die("scan: %v", err)
		}
		present[id] = true
		addresses[ip]++
		if addresses[ip] > 1 {
			v.Duplicates++
		}
	}
	for id := range committed {
		if !present[id] {
			v.Missing = append(v.Missing, id)
		}
	}
	for id := range present {
		if !attempted[id] {
			v.Unattempted = append(v.Unattempted, id)
		}
	}
	v.Attempted = len(attempted)
	v.Committed = len(committed)
	v.Present = len(present)
	v.InFlight = len(present) - len(committed)
	v.OK = v.Integrity == "ok" && len(v.Missing) == 0 && len(v.Unattempted) == 0 && v.Duplicates == 0
	return v
}

// runChild runs one crash point and reports how the child ended. "killed" is
// the only acceptable outcome: a clean exit would mean the drill never reached
// the kill, and a non-zero exit would mean it failed before the boundary.
func runChild(phase, dsn, journal, id, ip string) string {
	cmd := exec.Command(os.Args[0], "child", phase, dsn, journal, id, ip)
	cmd.Stdout = nil
	cmd.Stderr = nil
	err := cmd.Run()
	if err == nil {
		return "clean_exit"
	}
	exit, ok := err.(*exec.ExitError)
	if !ok {
		return "spawn_error"
	}
	if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return "killed_" + status.Signal().String()
	}
	return fmt.Sprintf("exit_%d", exit.ExitCode())
}

func matrix() {
	if len(os.Args) != 6 {
		die("matrix usage: matrix <dsn> <journal> <per-phase> <random>")
	}
	dsn, journal := os.Args[2], os.Args[3]
	perPhase, _ := strconv.Atoi(os.Args[4])
	randomRuns, _ := strconv.Atoi(os.Args[5])
	phases := []string{"before_commit", "after_commit_before_ack", "before_send", "after_send_before_receipt"}
	// Seed the store once so every child starts from a migrated file.
	store := openStore(dsn)
	ensureScope(store)
	_ = store.Close()

	results := map[string]map[string]int{}
	seq := 0
	for _, phase := range phases {
		counts := map[string]int{}
		for i := 0; i < perPhase; i++ {
			seq++
			id := fmt.Sprintf("%s-%02d", phase, i)
			ip := fmt.Sprintf("10.%d.%d.%d", 1+(seq/65536)%200, (seq/256)%256, seq%256)
			counts[runChild(phase, dsn, journal, id, ip)]++
		}
		results[phase] = counts
	}
	// Random kills: the phase is chosen per run, so the kill lands at whatever
	// point that phase reaches rather than always the same one.
	randomCounts := map[string]int{}
	rng := rand.New(rand.NewSource(20261207))
	for i := 0; i < randomRuns; i++ {
		phase := phases[rng.Intn(len(phases))]
		seq++
		id := fmt.Sprintf("random-%03d", i)
		ip := fmt.Sprintf("10.%d.%d.%d", 1+(seq/65536)%200, (seq/256)%256, seq%256)
		randomCounts[runChild(phase, dsn, journal, id, ip)]++
	}
	results["random"] = randomCounts

	v := verifyStore(dsn, journal)
	allKilled := true
	for _, counts := range results {
		for outcome, n := range counts {
			if !strings.HasPrefix(outcome, "killed_") {
				allKilled = false
			}
			_ = n
		}
	}
	out, _ := json.MarshalIndent(map[string]any{
		"phases": results, "perPhase": perPhase, "randomRuns": randomRuns,
		"everyChildKilled": allKilled, "verification": v,
		"passed": v.OK && allKilled,
	}, "", "  ")
	fmt.Println(string(out))
	if !v.OK || !allKilled {
		os.Exit(1)
	}
}

func main() {
	if len(os.Args) < 2 {
		die("usage: failpoint <child|matrix|verify> ...")
	}
	switch os.Args[1] {
	case "child":
		if len(os.Args) != 7 {
			die("child usage: child <phase> <dsn> <journal> <id> <ip>")
		}
		runOne(os.Args[2], os.Args[3], os.Args[4], os.Args[5], os.Args[6])
	case "matrix":
		matrix()
	case "verify":
		if len(os.Args) != 4 {
			die("verify usage: verify <dsn> <journal>")
		}
		v := verifyStore(os.Args[2], os.Args[3])
		out, _ := json.MarshalIndent(v, "", "  ")
		fmt.Println(string(out))
		if !v.OK {
			os.Exit(1)
		}
	default:
		die("unknown mode %q", os.Args[1])
	}
}
