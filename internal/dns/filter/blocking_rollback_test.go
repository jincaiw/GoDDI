package filter

import (
	"testing"
	"time"
)

func engineWithBlock(t *testing.T) *FilterEngine {
	t.Helper()
	fe := NewFilterEngine(false)
	fe.BlockListMgr.AddList(&BlockList{ID: "l1", Name: "custom", Type: "custom", Enabled: true})
	fe.BlockListMgr.AddRule("l1", MatchRule{Pattern: "blocked.example.", MatchType: "exact", Enabled: true})
	return fe
}

// T019: a mis-block has to be reversible without restarting anything. The
// master switch is the rollback an operator reaches for when a list turns out
// to block a name the business depends on.
func TestAMisBlockCanBeRolledBackWithTheMasterSwitch(t *testing.T) {
	fe := engineWithBlock(t)
	if !fe.Check("blocked.example.", "192.0.2.1").Blocked {
		t.Fatal("the fixture did not block, so nothing is being rolled back")
	}

	fe.SetBlockingEnabled(false)
	if fe.Check("blocked.example.", "192.0.2.1").Blocked {
		t.Fatal("the master switch did not lift the block")
	}
	enabled, until := fe.BlockingStatus()
	if enabled || !until.IsZero() {
		t.Fatalf("status = (%v, %v), want disabled with no expiry", enabled, until)
	}

	// And it can be turned back on: a rollback must not be a one-way door.
	fe.SetBlockingEnabled(true)
	if !fe.Check("blocked.example.", "192.0.2.1").Blocked {
		t.Fatal("blocking did not come back after the rollback")
	}
}

// A temporary suspension is bounded: it must expire on its own, or a "for five
// minutes" pause becomes permanent and nobody notices.
func TestATemporarySuspensionExpiresOnItsOwn(t *testing.T) {
	fe := engineWithBlock(t)
	fe.TemporaryDisableBlocking(time.Minute)

	enabled, until := fe.BlockingStatus()
	if enabled {
		t.Fatal("the suspension did not take effect")
	}
	if until.IsZero() {
		t.Fatal("the suspension reported no expiry")
	}
	if fe.Check("blocked.example.", "192.0.2.1").Blocked {
		t.Fatal("a suspended pipeline still blocked")
	}

	// Clearing it re-enables blocking immediately.
	fe.TemporaryDisableBlocking(0)
	if enabled, _ := fe.BlockingStatus(); !enabled {
		t.Fatal("clearing the suspension did not restore blocking")
	}
	if !fe.Check("blocked.example.", "192.0.2.1").Blocked {
		t.Fatal("blocking did not return after the suspension was cleared")
	}
}

// An already-expired suspension is not a suspension.
func TestAnExpiredSuspensionIsNotHonoured(t *testing.T) {
	fe := engineWithBlock(t)
	fe.blockingDisabledUntil.Store(time.Now().Add(-time.Minute).Unix())

	if enabled, _ := fe.BlockingStatus(); !enabled {
		t.Fatal("an expired suspension still disabled blocking")
	}
	if !fe.Check("blocked.example.", "192.0.2.1").Blocked {
		t.Fatal("an expired suspension still lifted the block")
	}
}

// The allow list outranks the block list, so an operator can rescue one name
// without disabling the whole pipeline.
func TestAnAllowRuleRescuesOneNameWithoutDisablingThePipeline(t *testing.T) {
	fe := engineWithBlock(t)
	fe.AllowListMgr.AddRule(MatchRule{Pattern: "blocked.example.", MatchType: "exact", Enabled: true})

	if fe.Check("blocked.example.", "192.0.2.1").Blocked {
		t.Fatal("the allow list did not override the block list")
	}
	if enabled, _ := fe.BlockingStatus(); !enabled {
		t.Fatal("the pipeline was disabled to rescue one name")
	}
}
