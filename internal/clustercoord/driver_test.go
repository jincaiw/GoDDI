package clustercoord

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// fakeTransport answers as a set of peers that agree with everything, which is
// the "healthy cluster" case.
type fakeTransport struct {
	mu        sync.Mutex
	reachable map[string]bool
	votes     int
	acks      int
}

func newFakeTransport(reachable ...string) *fakeTransport {
	m := make(map[string]bool, len(reachable))
	for _, id := range reachable {
		m[id] = true
	}
	return &fakeTransport{reachable: m}
}

func (f *fakeTransport) RequestVote(ctx context.Context, peer string, term int64) (VoteResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.reachable[peer] {
		return VoteResponse{}, errors.New("unreachable")
	}
	f.votes++
	return VoteResponse{Term: term, Granted: true}, nil
}

func (f *fakeTransport) Acknowledge(ctx context.Context, peer string, term int64, epoch int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.reachable[peer] {
		return errors.New("unreachable")
	}
	f.acks++
	return nil
}

func (f *fakeTransport) setReachable(peer string, ok bool) {
	f.mu.Lock()
	f.reachable[peer] = ok
	f.mu.Unlock()
}

func fastCoordConfig() Config {
	return Config{
		NodeID:            "a",
		Members:           []Member{{ID: "a"}, {ID: "b"}, {ID: "c", Witness: true}},
		ElectionTimeout:   120 * time.Millisecond,
		HeartbeatInterval: 20 * time.Millisecond,
	}
}

// The defect this driver exists to fix: without it a node never becomes leader,
// so with a coordinator installed every publish is refused forever. This test
// pins that the loop actually elects.
func TestDriverElectsAndTakesTheLease(t *testing.T) {
	coord, err := New(fastCoordConfig(), NewMemStore())
	if err != nil {
		t.Fatal(err)
	}
	d := &Driver{
		Coord:     coord,
		Transport: newFakeTransport("b"),
		Peers:     []string{"b"},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	go func() { _ = d.Run(ctx) }()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if coord.Role() == RoleLeader {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if coord.Role() != RoleLeader {
		t.Fatalf("the driver did not elect this node; role is %s", coord.Role())
	}
	if coord.Epoch() == 0 {
		t.Fatal("winning the lease must advance the epoch")
	}
	// And the point of it all: publishing is now authorized.
	if err := coord.AuthorizePublish(coord.Epoch()); err != nil {
		t.Fatalf("an elected leader must be able to publish: %v", err)
	}
}

// A leader that loses its majority must step down, and the loop must keep
// running so it can win again when the peer returns.
func TestDriverStepsDownAndRecoversWhenMajorityReturns(t *testing.T) {
	coord, err := New(fastCoordConfig(), NewMemStore())
	if err != nil {
		t.Fatal(err)
	}
	tr := newFakeTransport("b")
	d := &Driver{Coord: coord, Transport: tr, Peers: []string{"b"}}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	go func() { _ = d.Run(ctx) }()

	waitForRole(t, coord, RoleLeader, 2*time.Second)

	// The peer goes away. The leader must stop authorizing within the lease.
	tr.setReachable("b", false)
	waitForRole(t, coord, RoleFollower, 3*time.Second)
	if err := coord.AuthorizePublish(coord.Epoch()); err == nil {
		t.Fatal("a leader that lost its majority still authorizes publishes")
	}

	// The peer comes back. The loop must win the lease again, not stay stuck.
	tr.setReachable("b", true)
	waitForRole(t, coord, RoleLeader, 4*time.Second)
	if err := coord.AuthorizePublish(coord.Epoch()); err != nil {
		t.Fatalf("a recovered leader must authorize publishes again: %v", err)
	}
}

// A single-node membership is its own majority, so the driver must elect it with
// no transport at all. This is what keeps a one-node deployment working when
// someone turns the coordinator on.
func TestDriverElectsSingleNodeWithoutTransport(t *testing.T) {
	cfg := Config{
		NodeID:            "solo",
		Members:           []Member{{ID: "solo"}},
		ElectionTimeout:   60 * time.Millisecond,
		HeartbeatInterval: 20 * time.Millisecond,
	}
	coord, err := New(cfg, NewMemStore())
	if err != nil {
		t.Fatal(err)
	}
	d := &Driver{Coord: coord}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	go func() { _ = d.Run(ctx) }()
	waitForRole(t, coord, RoleLeader, 1500*time.Millisecond)
	if err := coord.AuthorizePublish(coord.Epoch()); err != nil {
		t.Fatalf("a single-node leader must authorize: %v", err)
	}
}

// Peers without a transport would mean an election this node always wins, which
// is exactly the split-brain the coordinator exists to prevent. It must refuse to
// start rather than pretend.
func TestDriverRefusesPeersWithoutTransport(t *testing.T) {
	coord, err := New(fastCoordConfig(), NewMemStore())
	if err != nil {
		t.Fatal(err)
	}
	d := &Driver{Coord: coord, Peers: []string{"b"}}
	if err := d.Run(context.Background()); err == nil {
		t.Fatal("a driver with peers but no transport was accepted")
	}
}

// A fenced node must not re-elect itself: rejoining is an operator action.
func TestDriverDoesNotUnfenceItself(t *testing.T) {
	coord, err := New(fastCoordConfig(), NewMemStore())
	if err != nil {
		t.Fatal(err)
	}
	if err := coord.Fence(); err != nil {
		t.Fatal(err)
	}
	d := &Driver{Coord: coord, Transport: newFakeTransport("b"), Peers: []string{"b"}}
	ctx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer cancel()
	go func() { _ = d.Run(ctx) }()
	time.Sleep(400 * time.Millisecond)
	if coord.Role() != RoleFenced {
		t.Fatalf("the driver unfenced the node; role is %s", coord.Role())
	}
}

func waitForRole(t *testing.T, c *Coordinator, want Role, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if c.Role() == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("role = %s, want %s within %s", c.Role(), want, within)
}

func TestFollowerDoesNotContestWhileReceivingHeartbeats(t *testing.T) {
	cfg := threeNode()
	cfg.ElectionTimeout = 250 * time.Millisecond
	cfg.HeartbeatInterval = 20 * time.Millisecond
	c, err := New(cfg, NewMemStore())
	if err != nil {
		t.Fatal(err)
	}
	d := Driver{Coord: c, Peers: []string{"b", "c"}, Transport: newFakeTransport("b", "c")}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	for i := 0; i < 16; i++ {
		if err := c.ObserveLeader(1, "b", 1); err != nil {
			t.Fatal(err)
		}
		time.Sleep(35 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if c.State().Term != 1 || c.Role() != RoleFollower {
		t.Fatalf("unexpected election: %+v", c.State())
	}
}
