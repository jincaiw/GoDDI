package leasepolicy

// Older SQLite replicas bound a Go time.Time directly. That wrote
// "YYYY-MM-DD HH:MM:SS[.fraction] ±HHMM zone", which julianday cannot read.
// Keep the numeric offset and fractional seconds. Do not guess an instant for
// malformed or numeric input (julianday would accept small integers as dates).
const zoneStartSQL = "(20+instr(substr(lease_end,20),' '))"

const instantSQL = `CASE WHEN lease_end GLOB '????-??-??[ T]??:??:??*' THEN
 COALESCE(julianday(lease_end),
 CASE WHEN substr(lease_end,11,1)=' ' AND substr(lease_end,` + zoneStartSQL + `) GLOB '[+-][0-9][0-9][0-9][0-9] ?*'
 THEN julianday(substr(lease_end,1,` + zoneStartSQL + `-2) ||
 substr(lease_end,` + zoneStartSQL + `,3) || ':' || substr(lease_end,` + zoneStartSQL + `+3,2)) END)
 END`

const unboundedSQL = "lower(trim(lease_end)) IN ('0xffffffff','4294967295')"

// LiveSQL returns true for unbounded or unexpired promises, NULL when unknown.
const LiveSQL = "(CASE WHEN " + unboundedSQL + " THEN 1 ELSE " + instantSQL + " > julianday('now') END)"

// PossiblyLiveSQL keeps an indeterminate promise protected in conflict checks.
const PossiblyLiveSQL = "COALESCE(" + LiveSQL + ",1)"

// ExpiredSQL only matches a proven expiry, never an indeterminate promise.
const ExpiredSQL = "(" + LiveSQL + " = 0)"

// ExpiredAtSQL takes a Julian day parameter to pin a multi-statement sweep.
const ExpiredAtSQL = "(NOT (" + unboundedSQL + ") AND " + instantSQL + " <= ?)"
