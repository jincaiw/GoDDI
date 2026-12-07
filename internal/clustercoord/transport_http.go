package clustercoord

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// HTTPTransport carries votes and lease acknowledgements between nodes.
//
// It is the piece that makes the coordinator usable for more than one node: the
// election loop is only as meaningful as the channel it counts votes over, and a
// driver with peers and no transport is refused rather than allowed to elect
// itself. This is that channel.
//
// The protocol is deliberately small. Two endpoints, both POST, both authorised
// by a shared token compared in constant time:
//
//	POST /internal/cluster/coord/vote   {term, candidate} -> {term, granted, reason}
//	POST /internal/cluster/coord/ack    {term, epoch, leader} -> 200 or 409
//
// Both endpoints are idempotent because the election loop retries them: a vote
// request repeated in the same term must return the same answer, which the
// coordinator's durable VotedFor already guarantees, and an acknowledgement
// repeated for the same epoch is a no-op.
//
// The transport does not decide anything. It carries one request and returns one
// answer, and reports an unreachable peer as an error so the caller counts a
// missing answer rather than inventing one.
type HTTPTransport struct {
	// Peers maps a member id to its base URL, e.g. "http://node-b:6080".
	Peers map[string]string
	// Token authorises the peer endpoints. Both nodes must share it.
	Token string
	// Client is the HTTP client. A nil client gets a bounded default, because an
	// unbounded one would let a hung peer stall an election indefinitely.
	Client *http.Client
	// Timeout bounds one request. Defaults to 2s, which is below the default
	// election timeout so a slow peer cannot consume the whole window.
	Timeout time.Duration
	// NodeID is this node's id, sent with every request so a peer can record who
	// it voted for and who holds the lease. Without it the peer has no candidate
	// to vote for and refuses the request.
	NodeID string
}

// NewHTTPTransport builds a transport from "id=url" pairs.
//
// A malformed entry is an error rather than a skipped peer: silently dropping a
// voter changes the majority, and a majority that is smaller than the operator
// configured is how two leaders get elected.
func NewHTTPTransport(token string, peers map[string]string) (*HTTPTransport, error) {
	if strings.TrimSpace(token) == "" {
		return nil, fmt.Errorf("clustercoord: a peer token is required; without it there is no way to tell a peer from an intruder")
	}
	clean := make(map[string]string, len(peers))
	for id, url := range peers {
		id = strings.TrimSpace(id)
		url = strings.TrimSpace(url)
		if id == "" {
			return nil, fmt.Errorf("clustercoord: a peer has no id")
		}
		if !strings.HasPrefix(url, "http://") && !strings.HasPrefix(url, "https://") {
			return nil, fmt.Errorf("clustercoord: peer %q address %q must start with http:// or https://", id, url)
		}
		clean[id] = strings.TrimRight(url, "/")
	}
	return &HTTPTransport{
		Peers:   clean,
		Token:   token,
		Timeout: 2 * time.Second,
	}, nil
}

// RequestVote implements Transport.
func (t *HTTPTransport) RequestVote(ctx context.Context, peer string, term int64) (VoteResponse, error) {
	if t.NodeID == "" {
		return VoteResponse{}, fmt.Errorf("clustercoord: the transport has no node id, so a peer cannot record who it voted for")
	}
	body := voteWire{Term: term, Candidate: t.NodeID}
	var out voteReplyWire
	if err := t.post(ctx, peer, "/internal/cluster/coord/vote", body, &out); err != nil {
		return VoteResponse{}, err
	}
	return VoteResponse{Term: out.Term, Granted: out.Granted, Reason: out.Reason}, nil
}

// Acknowledge implements Transport.
//
// A 409 means the peer knows a newer term or epoch than the one presented, which
// is not an acknowledgement: the caller must stop believing it holds the lease.
// It is reported as an error rather than swallowed so the leader steps down.
func (t *HTTPTransport) Acknowledge(ctx context.Context, peer string, term int64, epoch int64) error {
	if t.NodeID == "" {
		return fmt.Errorf("clustercoord: the transport has no node id, so a peer cannot record who leads")
	}
	body := ackWire{Term: term, Epoch: epoch, From: t.NodeID}
	return t.post(ctx, peer, "/internal/cluster/coord/ack", body, nil)
}

type voteWire struct {
	Term      int64  `json:"term"`
	Candidate string `json:"candidate,omitempty"`
}

type voteReplyWire struct {
	Term    int64  `json:"term"`
	Granted bool   `json:"granted"`
	Reason  string `json:"reason,omitempty"`
}

type ackWire struct {
	Term  int64  `json:"term"`
	Epoch int64  `json:"epoch"`
	From  string `json:"from,omitempty"`
}

func (t *HTTPTransport) post(ctx context.Context, peer, path string, body any, out any) error {
	base, ok := t.Peers[peer]
	if !ok {
		return fmt.Errorf("clustercoord: peer %q has no configured address", peer)
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("clustercoord: encoding %s for %q: %w", path, peer, err)
	}
	timeout := t.Timeout
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, base+path, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("clustercoord: building %s for %q: %w", path, peer, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(TokenHeader, t.Token)

	client := t.Client
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("clustercoord: %s to %q: %w", path, peer, err)
	}
	defer func() { _ = resp.Body.Close() }()
	// Bound the reply so a misbehaving peer cannot make the leader read an
	// unbounded body during an election.
	limited := io.LimitReader(resp.Body, 64<<10)
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, limited)
		return fmt.Errorf("clustercoord: %s to %q returned %d", path, peer, resp.StatusCode)
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, limited)
		return nil
	}
	if err := json.NewDecoder(limited).Decode(out); err != nil {
		return fmt.Errorf("clustercoord: decoding %s reply from %q: %w", path, peer, err)
	}
	return nil
}

// TokenHeader is the header the peer endpoints read. It matches the
// configuration-replication header style so a deployment has one convention for
// internal peer calls.
const TokenHeader = "X-Goddi-Coord-Token"

// VoteHandler serves POST /internal/cluster/coord/vote.
//
// The handler is thin on purpose: the decision belongs to the coordinator, which
// persists the vote before answering, so this handler only translates.
func VoteHandler(c *Coordinator, token string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !authorizePeer(w, r, token) {
			return
		}
		var body voteWire
		if err := json.NewDecoder(io.LimitReader(r.Body, 8<<10)).Decode(&body); err != nil {
			http.Error(w, "clustercoord: malformed vote request", http.StatusBadRequest)
			return
		}
		resp, err := c.HandleVote(VoteRequest{Term: body.Term, Candidate: body.Candidate})
		if err != nil {
			// A failure to persist the vote must not be answered as a refusal:
			// that would look like "this node voted for someone else" and hide
			// the storage problem.
			http.Error(w, "clustercoord: "+err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(voteReplyWire{Term: resp.Term, Granted: resp.Granted, Reason: resp.Reason})
	}
}

// AckHandler serves POST /internal/cluster/coord/ack.
//
// An acknowledgement means "I have seen a leader for this term and epoch". A peer
// that has observed a newer term refuses with 409, which the leader treats as a
// lost acknowledgement.
func AckHandler(c *Coordinator, token string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !authorizePeer(w, r, token) {
			return
		}
		var body ackWire
		if err := json.NewDecoder(io.LimitReader(r.Body, 8<<10)).Decode(&body); err != nil {
			http.Error(w, "clustercoord: malformed acknowledgement", http.StatusBadRequest)
			return
		}
		state := c.State()
		if body.Term < state.Term {
			http.Error(w, "clustercoord: stale term", http.StatusConflict)
			return
		}
		// The leader must name itself. Without an id there is no way to record
		// who holds the lease, and observing an empty leader would fence this
		// node for no reason.
		if strings.TrimSpace(body.From) == "" {
			http.Error(w, "clustercoord: acknowledgement must name the leader", http.StatusBadRequest)
			return
		}
		// The peer is told who leads for this term, which is how a follower
		// learns the leader without a separate announcement endpoint.
		if err := c.ObserveLeader(body.Term, body.From, body.Epoch); err != nil {
			http.Error(w, "clustercoord: "+err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}
}

// authorizePeer checks the shared token in constant time and writes a refusal.
//
// An unset token fails closed: without one there is no way to tell a peer from an
// intruder, and accepting the request anyway would let anyone vote in an election.
func authorizePeer(w http.ResponseWriter, r *http.Request, token string) bool {
	if token == "" {
		http.Error(w, "clustercoord: peer endpoints are not enabled (no token configured)", http.StatusServiceUnavailable)
		return false
	}
	got := r.Header.Get(TokenHeader)
	if subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
		http.Error(w, "clustercoord: bad peer token", http.StatusUnauthorized)
		return false
	}
	return true
}
