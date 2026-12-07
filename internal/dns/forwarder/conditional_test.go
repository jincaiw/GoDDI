package forwarder

import (
	"testing"
)

// R6-005: a name no conditional forwarder claims must not be sent to the
// public default group by accident. The manager must be able to say "this is
// not mine" so the caller can refuse rather than forward an internal name to
// the internet.
func TestAnUnclaimedNameIsNotSilentlySentToTheDefaultGroup(t *testing.T) {
	m := NewConditionalForwarderManager(NewForwarderGroup(StrategySequential, 0))
	m.SetConditionals([]*ConditionalForwarder{
		{Domain: "corp.example.", Enabled: true, group: NewForwarderGroup(StrategySequential, 0)},
	})

	if got := m.Match("host.corp.example."); got == nil {
		t.Fatal("a configured domain did not match its conditional forwarder")
	}
	// A name outside every conditional is unclaimed. Whether the caller
	// forwards it to the default group or refuses is the caller's decision,
	// but the manager must not pretend a conditional matched.
	if got := m.Match("host.other.example."); got != nil {
		t.Fatal("an unclaimed name was reported as matching a conditional forwarder")
	}
}

// A lookalike domain must not match: "notcorp.example." ends with
// "corp.example." as a string but is a different zone, and forwarding it to
// the internal resolver would answer for a name the operator never claimed.
func TestALookalikeDomainDoesNotMatch(t *testing.T) {
	m := NewConditionalForwarderManager(NewForwarderGroup(StrategySequential, 0))
	m.SetConditionals([]*ConditionalForwarder{
		{Domain: "corp.example", Enabled: true, group: NewForwarderGroup(StrategySequential, 0)},
	})
	for _, name := range []string{"notcorp.example.", "evilcorp.example."} {
		if got := m.Match(name); got != nil {
			t.Errorf("%s matched the corp.example conditional", name)
		}
	}
	for _, name := range []string{"corp.example.", "host.corp.example.", "a.b.corp.example."} {
		if got := m.Match(name); got == nil {
			t.Errorf("%s did not match the corp.example conditional", name)
		}
	}
}

// The longest matching conditional wins, so a more specific rule is not
// shadowed by a broader one.
func TestTheMostSpecificConditionalWins(t *testing.T) {
	broad := NewForwarderGroup(StrategySequential, 0)
	specific := NewForwarderGroup(StrategySequential, 0)
	m := NewConditionalForwarderManager(NewForwarderGroup(StrategySequential, 0))
	m.SetConditionals([]*ConditionalForwarder{
		{Domain: "example.", Enabled: true, group: broad},
		{Domain: "corp.example.", Enabled: true, group: specific},
	})
	if got := m.Match("host.corp.example."); got == nil || got.group != specific {
		t.Fatal("the broader conditional shadowed the more specific one")
	}
	if got := m.Match("host.example."); got == nil || got.group != broad {
		t.Fatal("the broad conditional did not match its own name")
	}
}

// A disabled conditional is not a rule at all.
func TestADisabledConditionalIsIgnored(t *testing.T) {
	m := NewConditionalForwarderManager(NewForwarderGroup(StrategySequential, 0))
	m.SetConditionals([]*ConditionalForwarder{
		{Domain: "corp.example.", Enabled: false, group: NewForwarderGroup(StrategySequential, 0)},
	})
	if got := m.Match("host.corp.example."); got != nil {
		t.Fatal("a disabled conditional matched")
	}
}
