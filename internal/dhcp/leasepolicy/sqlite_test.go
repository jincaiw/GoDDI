package leasepolicy

import (
	"database/sql"
	"testing"

	_ "modernc.org/sqlite"
)

func TestSQLiteLeaseInstant(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const q = "SELECT " + LiveSQL + "," + PossiblyLiveSQL + "," + ExpiredSQL + "," + ExpiredAtSQL + " FROM (SELECT ? AS lease_end)"
	for _, tc := range []struct {
		end                 any
		live, expiredAtNoon bool
		unknown             bool
	}{
		{"2001-01-01 11:59:59", false, true, false},
		{"2001-01-01T12:00:00Z", false, true, false},
		{"2001-01-01 12:00:00.123456789 +0000 UTC", false, false, false},
		{"2001-01-01 20:00:00 +0800 CST", false, true, false},
		{"2001-01-01 04:30:01 -0730 -0730", false, false, false},
		{"2001-01-01T05:01:00-07:00", false, false, false},
		{"2199-01-01 08:31:10 +0000 UTC", true, false, false},
		{"0xffffffff", true, false, false},
		{"0xFFFFFFFF", true, false, false},
		{4294967295, true, false, false},
		{"malformed", false, false, true},
		{nil, false, false, true},
		{1, false, false, true},
		{"2001-01-01 12:00:00 +abcd UTC", false, false, true},
	} {
		var live, expired, at sql.NullBool
		var protected bool
		if err := db.QueryRow(q, 2451911.0, tc.end).Scan(&live, &protected, &expired, &at); err != nil {
			t.Fatal(err)
		}
		if live.Valid == tc.unknown || live.Bool != tc.live || protected != (tc.live || tc.unknown) || expired.Bool != (!tc.live && !tc.unknown) || at.Bool != tc.expiredAtNoon {
			t.Errorf("end=%v live=%v protected=%t expired=%v at=%v", tc.end, live, protected, expired, at)
		}
	}
}
