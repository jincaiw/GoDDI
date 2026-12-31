package capacity

import (
	"github.com/jincaiw/GoDDI/internal/config"
	"github.com/jincaiw/GoDDI/internal/dataplane"
	"github.com/jincaiw/GoDDI/internal/dhcp/lease"
	"path/filepath"
	"testing"
	"time"
)

func TestLowFreeHeldThroughMissingSampleAndRestart(t *testing.T) {
	l, err := ParseLimits("3", "60")
	if err != nil {
		t.Fatal(err)
	}
	db, err := dataplane.Open(config.DataPlaneLease, filepath.Join(t.TempDir(), "pool.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	m := New(db.DB, l)
	start := time.Now().UTC().Truncate(time.Second)
	sample := func(n int, held int, want int) Report {
		t.Helper()
		data := []lease.ScopeUsage{{Scope: "pool", Pool: 10, Held: held}}
		if held < 0 {
			data = nil
		}
		if err := m.sample(ctx, start.Add(time.Duration(n)*time.Second), data); err != nil {
			t.Fatal(err)
		}
		r, err := m.Read(ctx)
		if err != nil || len(r.Incidents) != want {
			t.Fatalf("t=%d report=%+v err=%v", n, r, err)
		}
		return r
	}
	sample(0, 8, 0)
	sample(30, 8, 0)
	sample(120, 8, 0) // gap invalidates pending duration
	sample(150, 9, 0)
	first := sample(180, 9, 1).Incidents[0]
	if first.AtStart != 1 || first.Recovered != nil || !first.FirstLow.Equal(start.Add(120*time.Second)) {
		t.Fatal(first)
	}
	sample(210, 10, 1)
	m = New(db.DB, l)
	if stale := sample(240, -1, 1).Incidents[0]; !stale.Stale || stale.Recovered != nil {
		t.Fatal(stale)
	}
	if again := sample(270, 10, 1).Incidents[0]; again.ID != first.ID || again.Recovered != nil {
		t.Fatal(again)
	}
	recovered := sample(300, 7, 1).Incidents[0]
	if recovered.ID != first.ID || recovered.Recovered == nil || *recovered.AtEnd != 3 {
		t.Fatal(recovered)
	}
	if _, err := ParseLimits("0", "x"); err == nil {
		t.Fatal("invalid threshold")
	}
}
