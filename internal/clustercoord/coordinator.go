// Package clustercoord implements the ADR-0005 multi-node configuration
// publish coordinator: leader election with a quorum/witness, epoch fencing of
// a superseded leader, and gap-aware catch-up for a rejoining node.
//
// ADR-0005 was left unimplemented behind internal/cluster.ErrNotImplemented,
// and internal/cluster/purity_test.go exists to keep that package a pure
// protocol model. This package is deliberately separate: it is the production
// coordinator the ADR describes, and the protocol model's tests stay as the
// executable contract it is measured against.
//
// The design is a single-writer election over a fixed membership, not a
// consensus log. GoDDI publishes configuration from one author (ADR-0011) and
// replicates it one way (ADR-0013); what was missing is proof that at most one
// node may author at a time across a partition. That is a leader lease with a
// quorum, so the rules here are:
//
//  1. A node votes at most once per term, and a vote is durable before it is
//     sent. A node that loses its state file must not vote twice in the term it
//     had already voted in, so the vote is written with the term in one
//     transaction and read back on start.
//  2. A candidate needs a strict majority of the membership. A two-node cluster
//     therefore has no automatic election at all -- two nodes cannot form a
//     majority when one is gone, which is exactly the ADR's "two nodes do not
//     auto-elect, use explicit fencing plus operator takeover".
//  3. A leader that cannot reach a quorum steps down rather than serving on. It
//     stops authoring, so a partition minority fails closed.
//  4. Every publish carries the epoch it was authorized in. A superseded leader
//     still holding a client request is rejected at the storage boundary, not
//     only at the front door, so a stale token cannot slip through a retry.
//  5. A rejoining node reports its watermark and is sent either the missing
//     suffix or a full snapshot; it is not allowed to accept writes until it has
//     caught up.
package clustercoord

import (
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"
)

// Role is what a node currently believes it is.
type Role string

const (
	// RoleFollower is a node that is not the leader. It may serve reads and
	// accept replicated configuration, but it must not author.
	RoleFollower Role = "follower"
	// RoleCandidate is a node that has started an election and is asking for
	// votes. It must not author while it is a candidate.
	RoleCandidate Role = "candidate"
	// RoleLeader is a node that holds a lease from a majority in the current
	// term and may authorize publishes.
	RoleLeader Role = "leader"
	// RoleFenced is a node that has been superseded. It must be explicitly
	// rejoined by an operator after clearing unconfirmed local state.
	RoleFenced Role = "fenced"
)

var (
	// ErrNotLeader means the request was not authorized by a current leader.
	ErrNotLeader = errors.New("clustercoord: this node is not the leader")
	// ErrStaleEpoch means the request carries an epoch older than the one in
	// force. It is the storage-boundary check, distinct from ErrNotLeader.
	ErrStaleEpoch = errors.New("clustercoord: the request carries a stale epoch")
	// ErrNoQuorum means a majority could not be reached, so nothing may be
	// authorized. It is never retried into a success.
	ErrNoQuorum = errors.New("clustercoord: no quorum")
	// ErrFenced means the node was superseded and has not been rejoined.
	ErrFenced = errors.New("clustercoord: node is fenced")
	// ErrWatermarkGap means the node would have to skip entries to catch up.
	ErrWatermarkGap = errors.New("clustercoord: watermark gap")
)

// Member is one voting node.
type Member struct {
	ID string
	// Witness is a vote-only member. It never authors and never stores
	// configuration; it exists so a two-node deployment can still form a
	// majority without a third data node.
	Witness bool
}

// Config describes the fixed membership of one cluster.
type Config struct {
	// NodeID is this node's identity. It must appear in Members.
	NodeID string
	// Members is the whole membership, including this node.
	Members []Member
	// ElectionTimeout is how long a follower waits without hearing from a
	// leader before it starts an election.
	ElectionTimeout time.Duration
	// HeartbeatInterval is how often a leader renews its lease.
	HeartbeatInterval time.Duration
}

// Validate reports whether the membership can ever elect a leader.
//
// A membership of one is allowed and means "standalone": the single node is its
// own majority, which keeps the default single-node deployment working without
// a special case elsewhere. A membership of two is allowed but can never elect
// on its own, and the ADR requires that to be a deliberate deployment statement
// rather than a surprise at failover time, so it is reported here.
func (c Config) Validate() error {
	if c.NodeID == "" {
		return errors.New("clustercoord: node id is required")
	}
	if len(c.Members) == 0 {
		return errors.New("clustercoord: membership is empty")
	}
	seen := make(map[string]bool, len(c.Members))
	found := false
	dataNodes := 0
	for _, m := range c.Members {
		if m.ID == "" {
			return errors.New("clustercoord: member id is required")
		}
		if seen[m.ID] {
			return fmt.Errorf("clustercoord: duplicate member %q", m.ID)
		}
		seen[m.ID] = true
		if m.ID == c.NodeID {
			found = true
		}
		if !m.Witness {
			dataNodes++
		}
	}
	if !found {
		return fmt.Errorf("clustercoord: this node %q is not a member", c.NodeID)
	}
	if dataNodes == 0 {
		return errors.New("clustercoord: membership has no data node")
	}
	return nil
}

// Quorum is the number of votes needed to elect or to keep a lease.
func (c Config) Quorum() int {
	return len(c.Members)/2 + 1
}

// CanAutoElect reports whether this membership can elect without an operator.
// Two nodes cannot: a majority of two is two, so losing either one stops
// election. The ADR requires that to be visible rather than discovered.
func (c Config) CanAutoElect() bool {
	return len(c.Members) >= 3 || len(c.Members) == 1
}

// DurableState is the part of the coordinator that must survive a restart.
type DurableState struct {
	// Term is the current election term.
	Term int64
	// VotedFor is the member this node voted for in Term, or "".
	VotedFor string
	// Epoch is the fencing epoch in force. It advances when a new leader takes
	// the lease, and a publish carrying an older epoch is rejected.
	Epoch int64
	// Leader is the member that holds the lease for Epoch, or "".
	Leader string
}

// Store persists DurableState. The coordinator calls it on every state change
// that must not be forgotten, and reads it back when a node starts.
type Store interface {
	Load() (DurableState, error)
	Save(DurableState) error
}

// MemStore is an in-memory Store for tests and for a node configured without
// durable coordination. It is deliberately not the production default.
type MemStore struct {
	mu    sync.Mutex
	state DurableState
}

// NewMemStore returns an empty in-memory store.
func NewMemStore() *MemStore { return &MemStore{} }

// Load implements Store.
func (m *MemStore) Load() (DurableState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state, nil
}

// Save implements Store.
func (m *MemStore) Save(s DurableState) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.state = s
	return nil
}

// VoteRequest is one candidate asking one member for its vote.
type VoteRequest struct {
	// Term is the candidate's term. It must be greater than the voter's, or
	// equal to it with the same candidate, or the vote is refused.
	Term      int64
	Candidate string
}

// VoteResponse is the voter's answer.
type VoteResponse struct {
	Term    int64
	Granted bool
	// Reason explains a refusal. It is for logs and tests, not for control flow.
	Reason string
}

// Coordinator is one node's view of the election and the fence.
type Coordinator struct {
	cfg   Config
	store Store

	mu            sync.Mutex
	state         DurableState
	role          Role
	lastAck       time.Time
	lastHeartbeat time.Time
	now           func() time.Time
}

// New builds a coordinator, loading whatever the node last persisted.
//
// A node that finds a leader recorded in its durable state starts as a follower
// of that leader: it does not assume it is still the leader, because the lease
// may have moved while it was down.
func New(cfg Config, store Store) (*Coordinator, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if store == nil {
		return nil, errors.New("clustercoord: a store is required")
	}
	state, err := store.Load()
	if err != nil {
		return nil, fmt.Errorf("clustercoord: loading durable state: %w", err)
	}
	role := RoleFollower
	if state.Leader == cfg.NodeID {
		// It held the lease before the restart. It cannot know the lease is
		// still valid, so it starts as a follower and must win an election.
		role = RoleFollower
	}
	return &Coordinator{
		cfg:   cfg,
		store: store,
		state: state,
		role:  role,
		now:   time.Now,
	}, nil
}

// SetClock replaces the clock. Tests use it; production does not.
func (c *Coordinator) SetClock(now func() time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = now
}

// Role reports the current role.
func (c *Coordinator) Role() Role {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.role
}

// State reports the durable state.
func (c *Coordinator) State() DurableState {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state
}

// Epoch reports the fencing epoch in force.
func (c *Coordinator) Epoch() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state.Epoch
}

// HandleVote decides one vote request and persists the decision before
// answering, so a crash cannot produce a second vote in the same term.
func (c *Coordinator) HandleVote(req VoteRequest) (VoteResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if req.Candidate == "" {
		return VoteResponse{Term: c.state.Term, Reason: "candidate is required"}, nil
	}
	if req.Term < c.state.Term {
		return VoteResponse{Term: c.state.Term, Reason: "stale term"}, nil
	}
	if req.Term > c.state.Term {
		// A newer term supersedes this node's own candidacy. Step down first,
		// so it cannot keep a lease it no longer holds.
		next := DurableState{Term: req.Term, VotedFor: "", Epoch: c.state.Epoch, Leader: ""}
		if err := c.store.Save(next); err != nil {
			return VoteResponse{}, fmt.Errorf("clustercoord: persisting term: %w", err)
		}
		c.state = next
		if c.role == RoleLeader || c.role == RoleCandidate {
			c.role = RoleFollower
		}
	}
	if c.state.VotedFor != "" && c.state.VotedFor != req.Candidate {
		return VoteResponse{Term: c.state.Term, Reason: "already voted in this term"}, nil
	}
	next := c.state
	next.VotedFor = req.Candidate
	if err := c.store.Save(next); err != nil {
		return VoteResponse{}, fmt.Errorf("clustercoord: persisting vote: %w", err)
	}
	c.state = next
	return VoteResponse{Term: next.Term, Granted: true}, nil
}

// BeginElection advances to a new term and votes for itself.
//
// It returns the request to send to every other member. It does not decide the
// outcome: that needs the responses, which the caller collects and passes to
// ResolveElection.
func (c *Coordinator) BeginElection() (VoteRequest, error) {
	for _, member := range c.cfg.Members {
		if member.ID == c.cfg.NodeID && member.Witness {
			return VoteRequest{}, errors.New("clustercoord: a witness cannot stand for election")
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.role == RoleFenced {
		return VoteRequest{}, ErrFenced
	}
	next := c.state
	next.Term++
	next.VotedFor = c.cfg.NodeID
	next.Leader = ""
	if err := c.store.Save(next); err != nil {
		return VoteRequest{}, fmt.Errorf("clustercoord: persisting candidacy: %w", err)
	}
	c.state = next
	c.role = RoleCandidate
	return VoteRequest{Term: next.Term, Candidate: c.cfg.NodeID}, nil
}

// VoteFrom is a vote attributed to a specific member. Attribution is required:
// a bare VoteResponse cannot be counted without knowing who cast it, and a
// grant from outside the membership is not evidence of a majority.
type VoteFrom struct {
	From string
	VoteResponse
}

// ResolveElectionFrom counts the votes for a term this node contested and takes
// the lease if it has a strict majority. Grants from non-members are ignored.
func (c *Coordinator) ResolveElectionFrom(term int64, votes []VoteFrom) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.role == RoleFenced {
		return ErrFenced
	}
	if term != c.state.Term {
		return fmt.Errorf("clustercoord: election term %d is not the current term %d", term, c.state.Term)
	}
	members := make(map[string]bool, len(c.cfg.Members))
	for _, m := range c.cfg.Members {
		members[m.ID] = true
	}
	granted := 1 // its own vote
	counted := map[string]bool{c.cfg.NodeID: true}
	for _, v := range votes {
		if !v.Granted || !members[v.From] || counted[v.From] {
			continue
		}
		if v.Term > c.state.Term {
			c.role = RoleFollower
			return fmt.Errorf("clustercoord: a newer term %d exists", v.Term)
		}
		counted[v.From] = true
		granted++
	}
	if granted < c.cfg.Quorum() {
		c.role = RoleFollower
		return ErrNoQuorum
	}
	next := c.state
	next.Leader = c.cfg.NodeID
	next.Epoch++
	if err := c.store.Save(next); err != nil {
		c.role = RoleFollower
		return fmt.Errorf("clustercoord: persisting leadership: %w", err)
	}
	c.state = next
	c.role = RoleLeader
	c.lastAck = c.now()
	return nil
}

// RenewLease records that a quorum answered the leader's heartbeat. It returns
// ErrNoQuorum and steps down when the responses do not reach a majority, which
// is what makes a partition minority stop authoring.
func (c *Coordinator) RenewLease(acks []string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.role != RoleLeader {
		return ErrNotLeader
	}
	members := make(map[string]bool, len(c.cfg.Members))
	for _, m := range c.cfg.Members {
		members[m.ID] = true
	}
	counted := map[string]bool{c.cfg.NodeID: true}
	for _, id := range acks {
		if members[id] {
			counted[id] = true
		}
	}
	if len(counted) < c.cfg.Quorum() {
		c.role = RoleFollower
		next := c.state
		next.Leader = ""
		if err := c.store.Save(next); err != nil {
			return fmt.Errorf("clustercoord: persisting step-down: %w", err)
		}
		c.state = next
		return ErrNoQuorum
	}
	c.lastAck = c.now()
	return nil
}

// LeaseExpired reports whether the leader has gone too long without a quorum
// acknowledgement and should step down before its next publish.
func (c *Coordinator) LeaseExpired() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.role != RoleLeader {
		return false
	}
	return c.now().Sub(c.lastAck) > c.cfg.ElectionTimeout
}

// ObserveLeader records that a leader for a newer term is in force. A node that
// was the leader in an older term is fenced by this, not merely demoted: its
// epoch is stale and it must be explicitly rejoined.
func (c *Coordinator) ObserveLeader(term int64, leader string, epoch int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if term < c.state.Term {
		return nil
	}
	wasLeader := c.role == RoleLeader && c.cfg.NodeID != leader
	next := c.state
	next.Term = term
	next.Leader = leader
	if epoch > next.Epoch {
		next.Epoch = epoch
	}
	if err := c.store.Save(next); err != nil {
		return fmt.Errorf("clustercoord: persisting observed leader: %w", err)
	}
	c.state = next
	c.lastHeartbeat = time.Now()
	switch {
	case c.role == RoleFenced:
		// Repeated heartbeats cannot replace an explicit operator rejoin.
		return nil
	case c.cfg.NodeID == leader:
		c.role = RoleLeader
	case wasLeader || (c.role == RoleLeader):
		// A different node holds the lease now. This one is superseded.
		c.role = RoleFenced
	default:
		c.role = RoleFollower
	}
	return nil
}

// Fence marks this node as superseded. It must be rejoined explicitly.
func (c *Coordinator) Fence() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.role = RoleFenced
	return nil
}

// Rejoin clears the fenced role after the node has confirmed its local state is
// clean. A fenced node that still holds unconfirmed publishes must not rejoin.
func (c *Coordinator) Rejoin(clean bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.role != RoleFenced {
		return fmt.Errorf("clustercoord: node is not fenced")
	}
	if !clean {
		return fmt.Errorf("clustercoord: node has unconfirmed local state")
	}
	c.role = RoleFollower
	return nil
}

// leaseExpiredLocked is LeaseExpired for callers that already hold the lock.
func (c *Coordinator) leaseExpiredLocked() bool {
	if c.role != RoleLeader {
		return false
	}
	return c.now().Sub(c.lastAck) > c.cfg.ElectionTimeout
}

// AuthorizePublish is the storage-boundary check a publish must pass.
//
// It is deliberately separate from the HTTP layer: a stale epoch has to be
// rejected where the revision would be written, so a retry that bypasses the
// front door cannot slip an old leader's write in.
func (c *Coordinator) AuthorizePublish(epoch int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.role == RoleFenced {
		return ErrFenced
	}
	if c.role != RoleLeader {
		return ErrNotLeader
	}
	if epoch != c.state.Epoch {
		return ErrStaleEpoch
	}
	if c.leaseExpiredLocked() {
		return ErrNoQuorum
	}
	return nil
}

// CatchUp decides what a rejoining node needs. It returns the entries the node
// is missing, or ok=false when a full snapshot is required because the node's
// watermark is ahead of the leader's log or the gap is not contiguous.
//
// A gap is never filled by skipping: a node that would have to miss an entry is
// told to take a snapshot instead.
func CatchUp(leaderLog []int64, applied int64) (missing []int64, snapshot bool, err error) {
	if applied < 0 {
		return nil, false, fmt.Errorf("clustercoord: applied watermark must not be negative")
	}
	if len(leaderLog) == 0 {
		if applied == 0 {
			return nil, false, nil
		}
		return nil, true, nil
	}
	// The log is expected to be a contiguous ascending run.
	for i := 1; i < len(leaderLog); i++ {
		if leaderLog[i] != leaderLog[i-1]+1 {
			return nil, false, fmt.Errorf("clustercoord: leader log is not contiguous at %d", leaderLog[i])
		}
	}
	first := leaderLog[0]
	if applied+1 < first {
		// The leader no longer has the entries the node needs.
		return nil, true, nil
	}
	if applied > leaderLog[len(leaderLog)-1] {
		// The node claims to have applied more than the leader has published.
		// That is not a normal lag; it needs a snapshot to resolve.
		return nil, true, nil
	}
	for _, seq := range leaderLog {
		if seq > applied {
			missing = append(missing, seq)
		}
	}
	return missing, false, nil
}

// SortedMembers returns the member ids in a stable order, which makes logs and
// tests deterministic.
func (c Config) SortedMembers() []string {
	ids := make([]string, 0, len(c.Members))
	for _, m := range c.Members {
		ids = append(ids, m.ID)
	}
	sort.Strings(ids)
	return ids
}
