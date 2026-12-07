// Package observation turns a raw data-plane report into a displayed fact and
// an allocation decision. It deliberately separates "what was seen" from "what
// we may conclude": a failed probe, an untrusted source and a stale observation
// are all facts, but none of them is permission to allocate an address.
package observation

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// Trust is how much weight an observation carries.
type Trust string

const (
	Trusted      Trust = "trusted"
	Corroborated Trust = "corroborated"
	Untrusted    Trust = "untrusted"
)

// Display is the separate UI fact: an expired observation is shown as expired
// rather than silently downgraded to unknown, and a conflict keeps its own
// state.
type Display string

const (
	DisplayUnknown   Display = "unknown"
	DisplayInUse     Display = "in_use"
	DisplayFree      Display = "free"
	DisplayContested Display = "contested"
	DisplayExpired   Display = "expired"
)

// Errors are refusals rather than warnings.
var (
	ErrInvalidSource = errors.New("observation has no raw source")
	ErrInvalidTime   = errors.New("observation has no usable time")
)

// Fact is a raw report with its provenance.
type Fact struct {
	State   string
	Source  string
	Trust   Trust
	At      time.Time
	Expires time.Time
}

// Result is the display state plus whether the fact may grant allocation.
type Result struct {
	Display     Display
	AllowsAlloc bool
	Reason      string
}

// Evaluate classifies a raw report. An absent or malformed time is refused:
// "we do not know when this was seen" must not become "recent enough".
func Evaluate(f Fact, now time.Time) (Result, error) {
	if strings.TrimSpace(f.Source) == "" {
		return Result{}, ErrInvalidSource
	}
	if f.At.IsZero() {
		return Result{}, ErrInvalidTime
	}
	expired := !f.Expires.IsZero() && now.After(f.Expires)
	if expired {
		return Result{Display: DisplayExpired, Reason: "observation expired"}, nil
	}
	switch strings.ToLower(strings.TrimSpace(f.State)) {
	case "in_use":
		return Result{Display: DisplayInUse, Reason: "reported in use"}, nil
	case "contested":
		// A conflict is always shown as a conflict, whatever its trust: hiding
		// it because the source is weak would make a known risk invisible.
		return Result{Display: DisplayContested, Reason: "reported contested"}, nil
	case "free":
		if f.Trust != Trusted && f.Trust != Corroborated {
			return Result{Display: DisplayUnknown, Reason: "untrusted free observation"}, nil
		}
		return Result{Display: DisplayFree, Reason: "trusted free observation"}, nil
	default:
		return Result{Display: DisplayUnknown, Reason: "no usable observation"}, nil
	}
}

// ProbeResult is the outcome of an active conflict probe. A probe that could
// not run is ProbeFailed, never ProbeFree: failure to observe is not evidence
// of absence.
type ProbeResult string

const (
	ProbeInUse  ProbeResult = "in_use"
	ProbeFree   ProbeResult = "free"
	ProbeFailed ProbeResult = "failed"
)

// ProbeToFact maps a probe outcome to an observation fact. A failed probe is
// untrusted and unknown, which keeps it out of the allocation candidate set.
func ProbeToFact(result ProbeResult, source string, at time.Time) (Fact, error) {
	if strings.TrimSpace(source) == "" {
		return Fact{}, ErrInvalidSource
	}
	if at.IsZero() {
		return Fact{}, ErrInvalidTime
	}
	switch result {
	case ProbeInUse:
		return Fact{State: "in_use", Source: source, Trust: Trusted, At: at}, nil
	case ProbeFree:
		return Fact{State: "free", Source: source, Trust: Trusted, At: at}, nil
	case ProbeFailed:
		return Fact{State: "unknown", Source: source, Trust: Untrusted, At: at,
			Expires: at}, nil
	default:
		return Fact{}, fmt.Errorf("unknown probe result %q", result)
	}
}
