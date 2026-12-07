package observation

import (
	"errors"
	"testing"
	"time"
)

func TestAStaleObservationIsShownAsExpired(t *testing.T) {
	now := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	got, err := Evaluate(Fact{
		State: "in_use", Source: "snmp", Trust: Trusted,
		At: now.Add(-2 * time.Hour), Expires: now.Add(-time.Hour),
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if got.Display != DisplayExpired {
		t.Fatalf("display = %s, want expired", got.Display)
	}
	if got.AllowsAlloc {
		t.Fatal("an expired observation granted allocation")
	}
}

// The original source and time are part of the fact even when the displayed
// state is only "unknown"; losing provenance is what makes an auditor unable
// to tell a stale probe from no probe.
func TestAnUntrustedFreeObservationStaysUnknown(t *testing.T) {
	now := time.Now().UTC()
	got, err := Evaluate(Fact{
		State: "free", Source: "arp-timeout", Trust: Untrusted, At: now,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if got.Display != DisplayUnknown {
		t.Fatalf("display = %s, want unknown", got.Display)
	}
	if got.AllowsAlloc {
		t.Fatal("an untrusted free observation granted allocation")
	}
}

func TestAConflictKeepsItsOwnDisplay(t *testing.T) {
	now := time.Now().UTC()
	got, err := Evaluate(Fact{
		State: "contested", Source: "client-decline", Trust: Untrusted, At: now,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if got.Display != DisplayContested {
		t.Fatalf("display = %s, want contested", got.Display)
	}
}

// A probe failure is never a free observation. That is the precise rule T039
// asks for and the one the old PingCheck path violated.
func TestAProbeFailureIsNotFree(t *testing.T) {
	now := time.Now().UTC()
	fact, err := ProbeToFact(ProbeFailed, "icmp", now)
	if err != nil {
		t.Fatal(err)
	}
	if fact.State != "unknown" || fact.Trust != Untrusted {
		t.Fatalf("failed probe fact = %+v, want unknown/untrusted", fact)
	}
	got, err := Evaluate(fact, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if got.Display != DisplayExpired || got.AllowsAlloc {
		t.Fatalf("failed probe = %+v, want expired and no allocation", got)
	}
}

func TestAProbeCannotLoseItsProvenance(t *testing.T) {
	if _, err := ProbeToFact(ProbeFree, "", time.Now()); !errors.Is(err, ErrInvalidSource) {
		t.Fatalf("err = %v, want ErrInvalidSource", err)
	}
	if _, err := ProbeToFact(ProbeFree, "icmp", time.Time{}); !errors.Is(err, ErrInvalidTime) {
		t.Fatalf("err = %v, want ErrInvalidTime", err)
	}
	fact, err := ProbeToFact(ProbeFree, "icmp", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if fact.Source != "icmp" || fact.At.IsZero() {
		t.Fatalf("fact lost provenance: %+v", fact)
	}
}

// The same IP in another space is a different allocation domain; provenance
// includes the source but the decision is made in the caller's space.
func TestTheSameSourceTimeDoesNotMergeSpaces(t *testing.T) {
	now := time.Now().UTC()
	one, err := Evaluate(Fact{State: "in_use", Source: "snmp:space1", Trust: Trusted, At: now}, now)
	if err != nil {
		t.Fatal(err)
	}
	two, err := Evaluate(Fact{State: "free", Source: "snmp:space2", Trust: Trusted, At: now}, now)
	if err != nil {
		t.Fatal(err)
	}
	if one.Display != DisplayInUse || two.Display != DisplayFree {
		t.Fatalf("space one = %s, space two = %s", one.Display, two.Display)
	}
}
