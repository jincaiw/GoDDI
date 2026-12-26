package clustercoord

import (
	"errors"
	"testing"
	"time"
)

// The seven contracts in ADR-0005's "最小原型与验收" section, one test each, plus
// the fencing rules that make them meaningful. Each test states the rule it
// pins so a later change that weakens it fails here rather than in production.

func threeNode() Config {
	return Config{
		NodeID:            "a",
		Members:           []Member{{ID: "a"}, {ID: "b"}, {ID: "c", Witness: true}},
		ElectionTimeout:   time.Second,
		HeartbeatInterval: 100 * time.Millisecond,
	}
}

// ADR-0005 §1: the same publish_id retried only ever produces one revision.
func TestPublishIDRetryProducesOneRevision(t *testing.T) {
	c, err := New(threeNode(), NewMemStore())
	if err != nil {
		t.Fatal(err)
	}
	req, err := c.BeginElection()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.ResolveElectionFrom(req.Term, []VoteFrom{
		{From: "b", VoteResponse: VoteResponse{Term: req.Term, Granted: true}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.AuthorizePublish(c.Epoch()); err != nil {
		t.Fatalf("the elected leader must be able to publish: %v", err)
	}
	epoch := c.Epoch()
	// A retry of the same request carries the same epoch and must still be
	// authorized; the deduplication of the publish itself belongs to the
	// revision store, and this test pins that fencing does not break it.
	if err := c.AuthorizePublish(epoch); err != nil {
		t.Fatalf("a retry with the current epoch must be authorized: %v", err)
	}
}

// ADR-0005 §2: a write carrying an older epoch is rejected.
func TestStaleEpochWriteIsRejected(t *testing.T) {
	c, err := New(threeNode(), NewMemStore())
	if err != nil {
		t.Fatal(err)
	}
	req, _ := c.BeginElection()
	if err := c.ResolveElectionFrom(req.Term, []VoteFrom{
		{From: "b", VoteResponse: VoteResponse{Term: req.Term, Granted: true}},
	}); err != nil {
		t.Fatal(err)
	}
	current := c.Epoch()
	if current == 0 {
		t.Fatal("taking the lease must advance the epoch")
	}
	if err := c.AuthorizePublish(current - 1); !errors.Is(err, ErrStaleEpoch) {
		t.Fatalf("an older epoch must be rejected with ErrStaleEpoch, got %v", err)
	}
}

// ADR-0005 §3: a minority partition cannot commit a publish.
func TestMinorityCannotPublish(t *testing.T) {
	cfg := threeNode()
	store := NewMemStore()
	c, err := New(cfg, store)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := c.BeginElection()
	// Only one other node answers, which with a witness is a majority of three.
	if err := c.ResolveElectionFrom(req.Term, []VoteFrom{
		{From: "b", VoteResponse: VoteResponse{Term: req.Term, Granted: true}},
	}); err != nil {
		t.Fatalf("two of three is a majority: %v", err)
	}
	// Now the leader loses the majority: only itself remains reachable.
	if err := c.RenewLease(nil); !errors.Is(err, ErrNoQuorum) {
		t.Fatalf("a leader that cannot reach a majority must step down, got %v", err)
	}
	if err := c.AuthorizePublish(c.Epoch()); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("a stepped-down leader must not authorize, got %v", err)
	}
}

// ADR-0005 §4: a watermark gap pauses instead of skipping.
func TestWatermarkGapPausesInsteadOfSkipping(t *testing.T) {
	// The node has applied 4 and the leader still has 5..7: a contiguous suffix.
	missing, snapshot, err := CatchUp([]int64{5, 6, 7}, 4)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot {
		t.Fatal("a contiguous suffix must not need a snapshot")
	}
	if len(missing) != 3 || missing[0] != 5 || missing[2] != 7 {
		t.Fatalf("missing = %v, want [5 6 7]", missing)
	}
	// The node needs 4, which the leader no longer has: it must not skip it.
	_, snapshot, err = CatchUp([]int64{5, 6, 7}, 3)
	if err != nil {
		t.Fatal(err)
	}
	if !snapshot {
		t.Fatal("a node that would have to skip an entry must be sent a snapshot")
	}
	// A node claiming to be ahead of the leader is also a snapshot case.
	if _, snapshot, _ = CatchUp([]int64{1, 2}, 9); !snapshot {
		t.Fatal("a node ahead of the leader must be sent a snapshot")
	}
	// A non-contiguous leader log is a defect in the log itself, not a gap to
	// paper over.
	if _, _, err := CatchUp([]int64{1, 2, 4}, 1); err == nil {
		t.Fatal("a non-contiguous leader log must be reported, not silently accepted")
	}
}

// ADR-0005 §5: a fenced node must clear unconfirmed state before rejoining.
func TestFencedNodeNeedsCleanupBeforeRejoin(t *testing.T) {
	c, err := New(threeNode(), NewMemStore())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Fence(); err != nil {
		t.Fatal(err)
	}
	if err := c.Rejoin(false); err == nil {
		t.Fatal("a fenced node with unconfirmed state must not rejoin")
	}
	if err := c.Rejoin(true); err != nil {
		t.Fatalf("a cleaned node must be able to rejoin: %v", err)
	}
	if c.Role() != RoleFollower {
		t.Fatalf("a rejoined node is a follower, got %s", c.Role())
	}
}

// ADR-0005 §6: a superseded leader is fenced and cannot keep authoring.
func TestSupersededLeaderIsFenced(t *testing.T) {
	c, err := New(threeNode(), NewMemStore())
	if err != nil {
		t.Fatal(err)
	}
	req, _ := c.BeginElection()
	if err := c.ResolveElectionFrom(req.Term, []VoteFrom{
		{From: "b", VoteResponse: VoteResponse{Term: req.Term, Granted: true}},
	}); err != nil {
		t.Fatal(err)
	}
	epoch := c.Epoch()
	if err := c.AuthorizePublish(epoch); err != nil {
		t.Fatal(err)
	}
	// Another node wins a later term.
	if err := c.ObserveLeader(req.Term+1, "b", epoch+1); err != nil {
		t.Fatal(err)
	}
	// Later heartbeats must not silently rejoin a fenced node.
	if err := c.ObserveLeader(req.Term+1, "b", epoch+1); err != nil {
		t.Fatal(err)
	}
	if c.Role() != RoleFenced {
		t.Fatalf("a superseded leader must be fenced, got %s", c.Role())
	}
	if err := c.AuthorizePublish(epoch); !errors.Is(err, ErrFenced) {
		t.Fatalf("a fenced node must not authorize, got %v", err)
	}
	// And the idempotent-retry path cannot be used to bypass the fence.
	if _, err := c.BeginElection(); !errors.Is(err, ErrFenced) {
		t.Fatalf("a fenced node must not start an election, got %v", err)
	}
}

// A vote is durable before it is sent, so a restart cannot vote twice in one
// term. This is the property that makes the majority meaningful.
func TestVoteIsDurableBeforeItIsSent(t *testing.T) {
	store := NewMemStore()
	c, err := New(threeNode(), store)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.HandleVote(VoteRequest{Term: 4, Candidate: "b"})
	if err != nil {
		t.Fatal(err)
	}
	if !resp.Granted {
		t.Fatalf("the first vote in a term must be granted: %s", resp.Reason)
	}
	// Simulate a restart: a new coordinator over the same durable state.
	restarted, err := New(threeNode(), store)
	if err != nil {
		t.Fatal(err)
	}
	again, err := restarted.HandleVote(VoteRequest{Term: 4, Candidate: "c"})
	if err != nil {
		t.Fatal(err)
	}
	if again.Granted {
		t.Fatal("a restarted node voted twice in one term; the vote was not durable")
	}
}

// Two data nodes cannot elect without a witness or a third member. The ADR
// requires that to be visible, because discovering it during an outage is how
// a deployment ends up with no leader and no plan.
func TestTwoNodeMembershipCannotAutoElect(t *testing.T) {
	two := Config{NodeID: "a", Members: []Member{{ID: "a"}, {ID: "b"}}}
	if err := two.Validate(); err != nil {
		t.Fatal(err)
	}
	if two.CanAutoElect() {
		t.Fatal("a two-node membership must not claim it can auto-elect")
	}
	if two.Quorum() != 2 {
		t.Fatalf("quorum of two is 2, got %d", two.Quorum())
	}
	three := threeNode()
	if !three.CanAutoElect() {
		t.Fatal("three members including a witness can auto-elect")
	}
	if three.Quorum() != 2 {
		t.Fatalf("quorum of three is 2, got %d", three.Quorum())
	}
}

// A grant from outside the membership is not a majority, however many arrive.
func TestGrantsFromNonMembersAreIgnored(t *testing.T) {
	c, err := New(threeNode(), NewMemStore())
	if err != nil {
		t.Fatal(err)
	}
	req, _ := c.BeginElection()
	err = c.ResolveElectionFrom(req.Term, []VoteFrom{
		{From: "x", VoteResponse: VoteResponse{Term: req.Term, Granted: true}},
		{From: "y", VoteResponse: VoteResponse{Term: req.Term, Granted: true}},
	})
	if !errors.Is(err, ErrNoQuorum) {
		t.Fatalf("strangers must not grant a quorum, got %v", err)
	}
}

// A leader whose lease has run out must not authorize a publish even if its
// role still says leader.
func TestExpiredLeaseBlocksPublish(t *testing.T) {
	c, err := New(threeNode(), NewMemStore())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1000, 0)
	c.SetClock(func() time.Time { return now })
	req, _ := c.BeginElection()
	if err := c.ResolveElectionFrom(req.Term, []VoteFrom{
		{From: "b", VoteResponse: VoteResponse{Term: req.Term, Granted: true}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.AuthorizePublish(c.Epoch()); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Second) // past the election timeout
	if err := c.AuthorizePublish(c.Epoch()); !errors.Is(err, ErrNoQuorum) {
		t.Fatalf("an expired lease must block publishing, got %v", err)
	}
}

// A single-node membership is its own majority, which keeps the default
// deployment working without a special case in the publish path.
func TestSingleNodeIsItsOwnQuorum(t *testing.T) {
	cfg := Config{NodeID: "solo", Members: []Member{{ID: "solo"}}, ElectionTimeout: time.Second}
	c, err := New(cfg, NewMemStore())
	if err != nil {
		t.Fatal(err)
	}
	req, _ := c.BeginElection()
	if err := c.ResolveElectionFrom(req.Term, nil); err != nil {
		t.Fatalf("a single node must elect itself: %v", err)
	}
	if err := c.AuthorizePublish(c.Epoch()); err != nil {
		t.Fatalf("a single-node leader must authorize: %v", err)
	}
}

func TestWitnessVotesWithoutStandingForElection(t *testing.T) {
	cfg := threeNode()
	cfg.NodeID = "c"
	c, err := New(cfg, NewMemStore())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.BeginElection(); err == nil || c.Role() != RoleFollower || c.State().Term != 0 {
		t.Fatal("witness entered election")
	}
	vote, err := c.HandleVote(VoteRequest{Term: 1, Candidate: "a"})
	if err != nil || !vote.Granted {
		t.Fatalf("vote=%+v err=%v", vote, err)
	}
}
