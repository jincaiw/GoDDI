package ha

import "testing"

// R9-012: every combination that is not a legal owner produces no DHCP packet.
//
// "No packet" has two ways of being true: the listener is dark (ServesClients
// false), or the request path withholds the reply (MayBind false). A state that
// is neither is a state where the node would answer a client while not being
// entitled to, so the property is expressed as "one of the two must hold" and
// checked over the whole state set rather than over the states someone
// remembered to list.
func TestNoIllegalStateCanProduceADHCPPacket(t *testing.T) {
	all := []State{
		StateSolo, StatePrimary, StatePrimaryDegraded, StatePaused,
		StateStandby, StateFenced,
	}
	legalOwner := map[State]bool{
		StateSolo:            true, // HA off: the node is the only authority
		StatePrimary:         true,
		StatePrimaryDegraded: true,
	}

	for _, s := range all {
		t.Run(string(s), func(t *testing.T) {
			if legalOwner[s] {
				// A legal owner must actually be able to serve, or the property
				// below would hold for the wrong reason.
				if !s.ServesClients() {
					t.Fatalf("legal owner state %q does not serve clients", s)
				}
				if !s.MayBind() {
					t.Fatalf("legal owner state %q may not bind", s)
				}
				return
			}
			if s.ServesClients() && s.MayBind() {
				t.Fatalf("state %q both serves clients and may bind, so it would acknowledge a client it does not own", s)
			}
		})
	}

	// An unrecognised state -- a value from a newer build, or a corrupted row --
	// must fail closed. The zero value is included because that is what an
	// uninitialised state looks like, and treating "" as primary is exactly the
	// mistake that would serve without an owner.
	for _, s := range []State{"", "unknown", "primary-ish", "PRIMARY"} {
		if s.MayBind() {
			t.Fatalf("unrecognised state %q may bind", s)
		}
		if s.ServesClients() {
			t.Fatalf("unrecognised state %q serves clients", s)
		}
	}
}

// The same property from the other end: a standby and a fenced node must not
// even listen, because a client that gets an OFFER from a node that will never
// ACK is worse off than one that gets silence.
func TestTheMirrorAndTheFencedNodeStayDarkEntirely(t *testing.T) {
	for _, s := range []State{StateStandby, StateFenced} {
		if s.ServesClients() {
			t.Errorf("state %q serves clients; it must be silent entirely", s)
		}
		if s.MayBind() {
			t.Errorf("state %q may bind", s)
		}
	}
}

// A paused node is deliberately reachable: it answers what it can refuse
// anyway, and withholds only the replies that would create or extend a
// promise. Asserting this keeps a future change from "simplifying" paused into
// a dark state and turning a lost second copy into every client losing sight
// of its server.
func TestAPausedNodeStaysReachableButCannotPromise(t *testing.T) {
	if !StatePaused.ServesClients() {
		t.Fatal("a paused node went dark; it must stay reachable")
	}
	if StatePaused.MayBind() {
		t.Fatal("a paused node may bind, so it would promise without a second copy")
	}
}
