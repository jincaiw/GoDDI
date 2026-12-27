package clustercoord

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// Driver runs the election loop that makes a Coordinator useful.
//
// The Coordinator by itself is a state machine: it can hold a lease and answer
// questions about it, but something has to actually contest elections and renew
// the lease. Without a driver a node stays a follower forever, and with a
// coordinator installed that means every configuration publish is refused
// forever -- a failure that looks like a broken console rather than a missing
// loop. The driver is therefore not optional glue; it is the half of the
// coordinator that makes the other half reachable.
//
// The loop is deliberately simple:
//
//   - A follower that has not heard from a leader for ElectionTimeout starts an
//     election.
//   - A candidate asks its peers for votes and, on a majority, takes the lease.
//   - A leader renews by asking its peers for acknowledgement, and steps down
//     when it cannot reach a majority.
//
// Peer transport is an interface rather than a fixed implementation: the same
// loop has to work against an in-process membership for tests, a single node
// with no peers, and a real network later. What it must not do is pretend a
// network exists where there is none, which is why a nil Transport with more
// than one member is refused rather than silently treated as "no peers, so I
// win".
type Driver struct {
	Coord *Coordinator
	// Transport carries votes and acknowledgements. It may be nil for a
	// single-node membership, where this node is its own majority.
	Transport Transport
	// Peers are the member ids to ask, excluding this node.
	Peers []string
	// Log receives role changes. A nil logger discards them.
	Log *slog.Logger

	mu          sync.Mutex
	lastContact time.Time
}

// Transport is the peer channel the driver needs.
//
// Both methods return the ids that answered. An implementation that cannot reach
// a peer simply omits it; the driver counts answers, so a missing peer is a
// missing vote rather than an error that stops the election.
type Transport interface {
	// RequestVote asks one peer for its vote in term.
	RequestVote(ctx context.Context, peer string, term int64) (VoteResponse, error)
	// Acknowledge asks one peer to confirm the leader's lease.
	Acknowledge(ctx context.Context, peer string, term int64, epoch int64) error
}

// Run drives elections until ctx is cancelled.
//
// It never returns an error for a lost election or an unreachable peer: those
// are normal states of a cluster, and stopping the loop on one would leave the
// node unable to ever recover. It returns only when ctx is done.
func (d *Driver) Run(ctx context.Context) error {
	if d.Coord == nil {
		return fmt.Errorf("clustercoord: a coordinator is required")
	}
	log := d.Log
	if log == nil {
		log = slog.New(discardHandler{})
	}
	if len(d.Peers) > 0 && d.Transport == nil {
		return fmt.Errorf("clustercoord: %d peers are configured but no transport is set; refusing to run an election this node would always win", len(d.Peers))
	}

	cfg := d.Coord.cfg
	ticker := time.NewTicker(cfg.HeartbeatInterval)
	defer ticker.Stop()

	d.mu.Lock()
	if d.lastContact.IsZero() {
		d.lastContact = time.Now()
	}
	d.mu.Unlock()
	previous := d.Coord.Role()

	for {
		select {
		case <-ctx.Done():
			return nil
		case now := <-ticker.C:
			// Inbound HTTP acknowledgements are recorded by the coordinator.
			// Read the latest contact on every tick instead of the startup copy.
			d.Coord.mu.Lock()
			heartbeat := d.Coord.lastHeartbeat
			d.Coord.mu.Unlock()
			d.mu.Lock()
			lastLeaderContact := d.lastContact
			d.mu.Unlock()
			if heartbeat.After(lastLeaderContact) {
				lastLeaderContact = heartbeat
			}
			role := d.Coord.Role()
			if role != previous {
				log.Info("cluster coordinator: role changed", "from", string(previous), "to", string(role),
					"term", d.Coord.State().Term, "epoch", d.Coord.Epoch())
				previous = role
			}

			switch role {
			case RoleLeader:
				_, ok := d.renew(ctx, log)
				if ok {
					d.setContact(now)
					continue
				}
				// RenewLease already stepped the node down when the majority
				// was unreachable; nothing more to do this tick.
				log.Warn("cluster coordinator: lost the majority, stepped down")

			case RoleFenced:
				// A fenced node does nothing on its own. Rejoining is an
				// operator action by contract, so the loop must not undo it.

			case RoleCandidate:
				// A candidacy that never resolved (the process was busy, or the
				// term moved on) is abandoned rather than left hanging.
				if now.Sub(lastLeaderContact) > cfg.ElectionTimeout {
					d.setContact(now)
				}

			default: // follower
				if now.Sub(lastLeaderContact) < cfg.ElectionTimeout {
					continue
				}
				d.setContact(now)
				d.contest(ctx, log)
			}
		}
	}
}

// contest runs one election and takes the lease if it wins.
func (d *Driver) contest(ctx context.Context, log *slog.Logger) {
	req, err := d.Coord.BeginElection()
	if err != nil {
		// Fenced nodes refuse to contest, which is the contract.
		log.Debug("cluster coordinator: not contesting", "error", err)
		return
	}
	votes := make([]VoteFrom, 0, len(d.Peers))
	for _, peer := range d.Peers {
		resp, err := d.Transport.RequestVote(ctx, peer, req.Term)
		if err != nil {
			log.Debug("cluster coordinator: peer did not answer a vote request", "peer", peer, "error", err)
			continue
		}
		votes = append(votes, VoteFrom{From: peer, VoteResponse: resp})
	}
	if err := d.Coord.ResolveElectionFrom(req.Term, votes); err != nil {
		log.Debug("cluster coordinator: election not won", "term", req.Term, "error", err)
		return
	}
	// Announce the result before followers reach their election deadline.
	if _, ok := d.renew(ctx, log); !ok {
		return
	}
	log.Info("cluster coordinator: won the election", "term", req.Term, "epoch", d.Coord.Epoch())
}

// renew asks the peers to acknowledge the lease and reports whether a majority
// answered.
func (d *Driver) renew(ctx context.Context, log *slog.Logger) ([]string, bool) {
	st := d.Coord.State()
	acks := make([]string, 0, len(d.Peers))
	for _, peer := range d.Peers {
		if err := d.Transport.Acknowledge(ctx, peer, st.Term, st.Epoch); err != nil {
			log.Debug("cluster coordinator: peer did not acknowledge", "peer", peer, "error", err)
			continue
		}
		acks = append(acks, peer)
	}
	if err := d.Coord.RenewLease(acks); err != nil {
		return acks, false
	}
	return acks, true
}

// ObserveLeaderContact records that a leader heartbeat was seen, which is what
// keeps a follower from contesting.
//
// The driver calls this from its transport callbacks; it is exported so a real
// transport can report an inbound heartbeat without owning the loop.
func (d *Driver) ObserveLeaderContact() {
	d.setContact(time.Now())
}

func (d *Driver) setContact(at time.Time) {
	d.mu.Lock()
	d.lastContact = at
	d.mu.Unlock()
}

// discardHandler drops every record. It exists so a nil Log means "quiet"
// rather than "panic on a nil logger".
type discardHandler struct{}

func (discardHandler) Enabled(context.Context, slog.Level) bool  { return false }
func (discardHandler) Handle(context.Context, slog.Record) error { return nil }
func (h discardHandler) WithAttrs([]slog.Attr) slog.Handler      { return h }
func (h discardHandler) WithGroup(string) slog.Handler           { return h }
