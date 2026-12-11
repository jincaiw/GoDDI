package ha

import (
	"errors"
	"testing"

	"github.com/jincaiw/GoDDI/internal/config"
)

// ORB-013: once a node is fenced it must stop producing DHCP output for the
// rest of its life as an author, and the only way back is as a mirror. The
// scenario is chained here because the individual pieces passing does not show
// that a node cannot slip between them: fence, keep a live-looking store, try
// to rejoin without confirming, try to take over, and check the state that
// gates ACKs at each step.
func TestAFencedNodeStaysSilentThroughTheWholeScenario(t *testing.T) {
	store := openStore(t, "fenced-primary")
	cfg := testConfig(t, "primary")

	// A node that was an author has watermarks from that life.
	if err := setMetaText(store.DB, metaSeq, "42"); err != nil {
		t.Fatal(err)
	}
	if err := setMetaText(store.DB, metaAckedSeq, "40"); err != nil {
		t.Fatal(err)
	}
	op := NewOperator(cfg, store)

	// Before fencing it may bind; this is the control that makes the rest
	// meaningful rather than a state nothing ever reaches.
	if status, err := op.Status(); err != nil {
		t.Fatal(err)
	} else if !status.State.MayBind() {
		t.Fatalf("a healthy primary may not bind: state %q", status.State)
	}

	if err := op.Fence(FenceOptions{Confirmed: true, Reason: "the peer is taking over"}); err != nil {
		t.Fatalf("fencing: %v", err)
	}

	// From here the node must not answer a REQUEST. MayBind is the single
	// predicate the request path consults, so this is the property that
	// produces "no DHCP output".
	status, err := op.Status()
	if err != nil {
		t.Fatal(err)
	}
	if status.State != StateFenced {
		t.Fatalf("state after fencing = %q, want %q", status.State, StateFenced)
	}
	if status.State.MayBind() {
		t.Fatal("a fenced node reports that it may still bind, so it would still answer REQUESTs")
	}
	if role, _ := EffectiveRole(cfg, store); role != RoleFenced {
		t.Fatalf("role after fencing = %q, want %q", role, RoleFenced)
	}

	// The fence must survive a restart. A fresh Operator over the same store is
	// what a restarted process sees: durable state and nothing else. If the
	// fence lived only in memory, the old primary would come back answering on
	// the next boot, which is the failure the fence exists to prevent.
	restarted := NewOperator(cfg, store)
	if status, err := restarted.Status(); err != nil {
		t.Fatalf("reading the status of the restarted node: %v", err)
	} else if status.State != StateFenced || status.State.MayBind() {
		t.Fatalf("after a restart the node reports state %q mayBind=%v, want a fenced node that may not bind",
			status.State, status.State.MayBind())
	}

	// A rejoin that is not confirmed is refused, and being refused must not
	// quietly lift the fence.
	if err := restarted.Rejoin(RejoinOptions{}); !errors.Is(err, ErrNoConfirmation) {
		t.Fatalf("unconfirmed rejoin = %v, want ErrNoConfirmation", err)
	}
	if status, _ := restarted.Status(); status.State.MayBind() {
		t.Fatal("a refused rejoin let the node bind again")
	}

	// With the peer gone and nothing proven, a takeover must be refused. The
	// node is not a standby, so it is refused on the role alone -- which is the
	// point: a fenced author cannot promote itself back into service.
	if _, err := restarted.Takeover(TakeoverOptions{Confirmed: true, OldPrimaryCannotWrite: true}); err == nil {
		t.Fatal("a fenced node promoted itself")
	}
	if status, _ := restarted.Status(); status.State.MayBind() {
		t.Fatal("a refused takeover let a fenced node bind again")
	}

	// The only way back is a confirmed rejoin, and it returns the node as a
	// standby/mirror -- never as the author it was.
	if err := restarted.Rejoin(RejoinOptions{Confirmed: true}); err != nil {
		t.Fatalf("confirmed rejoin: %v", err)
	}
	if role, _ := EffectiveRole(cfg, store); role != config.HARoleStandby {
		t.Fatalf("after a rejoin the role = %q, want standby", role)
	}
}
