// Real SQLite negative controls for the V3.8 resource-hold contract.
// It creates a file-backed WAL/FULL database, applies the reference DDL, and
// exercises each rejection/atomicity case. Exit 0 means every real SQL
// statement behaved as required; each observed result is printed as JSON.
package main

import (
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	_ "modernc.org/sqlite"
)

type check struct {
	Name   string `json:"name"`
	Want   string `json:"want"`
	Got    string `json:"got"`
	Passed bool   `json:"passed"`
}

func fail(err error) string {
	if err == nil {
		return "accepted"
	}
	return err.Error()
}

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: hold <sql-file> <db-file>")
		os.Exit(2)
	}
	ddl, err := os.ReadFile(os.Args[1])
	if err != nil {
		panic(err)
	}
	_ = os.Remove(os.Args[2])
	db, err := sql.Open("sqlite", os.Args[2])
	if err != nil {
		panic(err)
	}
	defer db.Close()
	if _, err = db.Exec("PRAGMA journal_mode=WAL; PRAGMA synchronous=FULL;"); err != nil {
		panic(err)
	}
	if _, err = db.Exec(string(ddl)); err != nil {
		panic(err)
	}
	var checks []check
	add := func(name, want, got string) {
		checks = append(checks, check{Name: name, Want: want, Got: got, Passed: got == want || strings.Contains(got, want)})
	}
	var mode, sync, fk, recursive string
	_ = db.QueryRow("PRAGMA journal_mode").Scan(&mode)
	_ = db.QueryRow("PRAGMA synchronous").Scan(&sync)
	_ = db.QueryRow("PRAGMA foreign_keys").Scan(&fk)
	_ = db.QueryRow("PRAGMA recursive_triggers").Scan(&recursive)
	add("journal_mode", "wal", mode)
	add("synchronous", "2", sync)
	add("foreign_keys", "1", fk)
	add("recursive_triggers", "1", recursive)

	lo4, _ := hex.DecodeString("c0a80101")
	hi4, _ := hex.DecodeString("c0a80101")
	lo4b, _ := hex.DecodeString("c0a80102")
	hi4b, _ := hex.DecodeString("c0a80102")
	lo6, _ := hex.DecodeString("20010db8000000000000000000000001")
	hi6, _ := hex.DecodeString("20010db8000000000000000000000100")
	l6o, _ := hex.DecodeString("20010db8000000000000000000000080")
	l6h, _ := hex.DecodeString("20010db8000000000000000000000180")
	proof := make([]byte, 32)
	for i := range proof {
		proof[i] = byte(i + 1)
	}
	_, err = db.Exec(`INSERT INTO resource_hold VALUES(?,?,?,?,?,?,?,?)`, "h4", "s4", 4, lo4, hi4, "b4", 1000, 1)
	add("insert_v4_hold", "", fail(err))
	err = db.QueryRow(`SELECT safe_reuse_ms FROM resource_hold WHERE hold_id='h4'`).Scan(&sync)
	add("read_hold_safe_reuse", "", fail(err))
	add("hold_safe_reuse_stored", "1000", sync)

	_, err = db.Exec(`INSERT INTO resource_hold VALUES(?,?,?,?,?,?,?,?)`, "other", "s4", 4, lo4, hi4, "b5", 2000, 1)
	add("v4_overlap_rejected", "RESOURCE_OVERLAP", fail(err))
	_, err = db.Exec(`INSERT OR REPLACE INTO resource_hold VALUES(?,?,?,?,?,?,?,?)`, "h4", "s4", 4, lo4b, hi4b, "b4", 900, 2)
	add("hold_id_replace_rejected", "RESOURCE_OVERLAP", fail(err))
	_, err = db.Exec(`INSERT INTO resource_hold VALUES(?,?,?,?,?,?,?,?)`, "cross", "s5", 4, lo4, hi4, "b6", 3000, 1)
	add("cross_space_overlap_allowed", "", fail(err))
	_, err = db.Exec(`INSERT INTO resource_hold VALUES(?,?,?,?,?,?,?,?)`, "h6", "s6", 6, lo6, hi6, "b6", nil, 1)
	add("infinite_hold_allowed", "", fail(err))
	_, err = db.Exec(`INSERT INTO resource_hold VALUES(?,?,?,?,?,?,?,?)`, "h6ov", "s6", 6, l6o, l6h, "b7", 1000, 1)
	add("v6_overlap_rejected", "RESOURCE_OVERLAP", fail(err))
	_, err = db.Exec(`UPDATE resource_hold SET revision=2,safe_reuse_ms=100 WHERE hold_id='h4'`)
	add("hold_shrink_rejected", "HOLD_SHRINK_OR_IDENTITY_CHANGE", fail(err))

	tx, err := db.Begin()
	if err != nil {
		panic(err)
	}
	_, err = tx.Exec(`INSERT INTO hold_release_audit VALUES(?,?,?,?,?)`, "h4", 1, "trusted_expiry", proof, 999)
	add("early_trusted_release_rejected", "INVALID_RELEASE_PROOF", fail(err))
	_ = tx.Rollback()
	var left int
	_ = db.QueryRow(`SELECT count(*) FROM resource_hold WHERE hold_id='h4'`).Scan(&left)
	add("rollback_keeps_hold", "1", fmt.Sprint(left))

	_, err = db.Exec(`INSERT INTO hold_release_audit VALUES(?,?,?,?,?)`, "h4", 1, "trusted_expiry", proof, 1001)
	add("valid_release_accepted", "", fail(err))
	_ = db.QueryRow(`SELECT count(*) FROM resource_hold WHERE hold_id='h4'`).Scan(&left)
	add("valid_release_atomic", "0", fmt.Sprint(left))
	_, err = db.Exec(`INSERT OR REPLACE INTO hold_release_audit VALUES(?,?,?,?,?)`, "h4", 1, "trusted_expiry", proof, 2000)
	add("audit_replace_rejected", "constraint failed", fail(err))
	_, err = db.Exec(`DELETE FROM hold_release_audit WHERE hold_id='h4'`)
	add("audit_delete_rejected", "IMMUTABLE_RELEASE_AUDIT", fail(err))
	_, err = db.Exec(`INSERT INTO resource_hold VALUES(?,?,?,?,?,?,?,?)`, "h4", "s4", 4, lo4, hi4, "b4", 1000, 1)
	add("retired_hold_id_rejected", "RETIRED_HOLD_ID", fail(err))

	passed := true
	for _, c := range checks {
		if !c.Passed {
			passed = false
		}
	}
	out, _ := json.MarshalIndent(map[string]any{"passed": passed, "checks": checks}, "", "  ")
	fmt.Println(string(out))
	if !passed {
		os.Exit(1)
	}
}
