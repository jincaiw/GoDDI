package clustercoord

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// newPeerServer serves the two peer endpoints for one coordinator.
func newPeerServer(t *testing.T, c *Coordinator, token string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("POST /internal/cluster/coord/vote", VoteHandler(c, token))
	mux.Handle("POST /internal/cluster/coord/ack", AckHandler(c, token))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func memberConfig(id string) Config {
	return Config{
		NodeID:            id,
		Members:           []Member{{ID: "a"}, {ID: "b"}, {ID: "c", Witness: true}},
		ElectionTimeout:   time.Second,
		HeartbeatInterval: 100 * time.Millisecond,
	}
}

// A vote must travel over real HTTP and come back granted, and the peer must have
// persisted it before answering: that is what makes a majority meaningful.
func TestHTTPTransportCarriesAVote(t *testing.T) {
	peer, err := New(memberConfig("b"), NewMemStore())
	if err != nil {
		t.Fatal(err)
	}
	srv := newPeerServer(t, peer, "shared-token-0123456789")
	tr, err := NewHTTPTransport("shared-token-0123456789", map[string]string{"b": srv.URL})
	tr.NodeID = "a"
	if err != nil {
		t.Fatal(err)
	}
	resp, err := tr.RequestVote(context.Background(), "b", 5)
	if err != nil {
		t.Fatalf("vote request: %v", err)
	}
	if !resp.Granted || resp.Term != 5 {
		t.Fatalf("reply = %+v, want granted in term 5", resp)
	}
	// And the vote is durable on the peer, so a second candidate in the same
	// term is refused.
	second, err := peer.HandleVote(VoteRequest{Term: 5, Candidate: "c"})
	if err != nil {
		t.Fatal(err)
	}
	if second.Granted {
		t.Fatal("the peer granted a second vote in the same term")
	}
}

// A peer that does not share the token must not be able to vote. Without this an
// intruder could hand a candidate the majority it needs.
func TestHTTPTransportRejectsABadToken(t *testing.T) {
	peer, _ := New(memberConfig("b"), NewMemStore())
	srv := newPeerServer(t, peer, "shared-token-0123456789")
	tr, err := NewHTTPTransport("wrong-token-0123456789", map[string]string{"b": srv.URL})
	tr.NodeID = "a"
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tr.RequestVote(context.Background(), "b", 1); err == nil {
		t.Fatal("a vote with a bad token was accepted")
	}
	// The refusal must be an error, not a granted=false answer: a refusal to
	// authenticate is not a vote against, and counting it as one would let an
	// attacker suppress an election.
	if state := peer.State(); state.VotedFor != "" {
		t.Fatalf("the peer recorded a vote for %q despite a bad token", state.VotedFor)
	}
}

// The endpoints must fail closed when no token is configured at all.
func TestPeerEndpointsFailClosedWithoutAToken(t *testing.T) {
	peer, _ := New(memberConfig("b"), NewMemStore())
	srv := newPeerServer(t, peer, "")
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/internal/cluster/coord/vote",
		strings.NewReader(`{"term":1,"candidate":"a"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(TokenHeader, "")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 when no token is configured", resp.StatusCode)
	}
}

// An acknowledgement teaches the follower who leads, and a stale term is refused
// so a superseded leader cannot keep counting acknowledgements.
func TestHTTPTransportAcknowledgeAndStaleTerm(t *testing.T) {
	follower, err := New(memberConfig("b"), NewMemStore())
	if err != nil {
		t.Fatal(err)
	}
	// Move the follower to a newer term so the leader below is stale.
	if _, err := follower.HandleVote(VoteRequest{Term: 9, Candidate: "c"}); err != nil {
		t.Fatal(err)
	}
	srv := newPeerServer(t, follower, "shared-token-0123456789")
	tr, err := NewHTTPTransport("shared-token-0123456789", map[string]string{"b": srv.URL})
	tr.NodeID = "a"
	if err != nil {
		t.Fatal(err)
	}

	// A stale term is refused.
	if err := tr.Acknowledge(context.Background(), "b", 4, 4); err == nil {
		t.Fatal("an acknowledgement for a stale term was accepted")
	}

	// A current term is accepted and teaches the follower the leader.
	// The transport does not send the leader id, so drive the handler directly to
	// assert the observation, which is what a real leader's ack carries.
	body := `{"term":9,"epoch":3,"from":"a"}`
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/internal/cluster/coord/ack", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(TokenHeader, "shared-token-0123456789")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("ack status = %d, want 200", resp.StatusCode)
	}
	if state := follower.State(); state.Leader != "a" || state.Epoch != 3 {
		t.Fatalf("follower did not record the leader: %+v", state)
	}
}

// An acknowledgement that does not name the leader is refused, because observing
// an empty leader would fence the follower for no reason.
func TestAckWithoutLeaderIsRefused(t *testing.T) {
	peer, _ := New(memberConfig("b"), NewMemStore())
	srv := newPeerServer(t, peer, "shared-token-0123456789")
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/internal/cluster/coord/ack",
		strings.NewReader(`{"term":3,"epoch":1}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(TokenHeader, "shared-token-0123456789")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
	if peer.Role() == RoleFenced {
		t.Fatal("an acknowledgement without a leader fenced the peer")
	}
}

// The transport is only useful if the driver can use it end to end: two nodes over
// real HTTP must produce a leader.
func TestDriverElectsOverHTTP(t *testing.T) {
	peer, err := New(memberConfig("b"), NewMemStore())
	if err != nil {
		t.Fatal(err)
	}
	srv := newPeerServer(t, peer, "shared-token-0123456789")

	self, err := New(memberConfig("a"), NewMemStore())
	if err != nil {
		t.Fatal(err)
	}
	tr, err := NewHTTPTransport("shared-token-0123456789", map[string]string{"b": srv.URL})
	tr.NodeID = "a"
	if err != nil {
		t.Fatal(err)
	}
	d := &Driver{Coord: self, Transport: tr, Peers: []string{"b"}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() { _ = d.Run(ctx) }()

	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if self.Role() == RoleLeader {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if self.Role() != RoleLeader {
		t.Fatalf("the node did not win an election over HTTP; role is %s", self.Role())
	}
	if err := self.AuthorizePublish(self.Epoch()); err != nil {
		t.Fatalf("the elected leader must authorize publishes: %v", err)
	}
}

// A peer whose address is not configured is an error, not a silent skip: a
// dropped voter is a smaller majority than the operator configured.
func TestHTTPTransportRefusesUnknownPeerAndBadConfig(t *testing.T) {
	if _, err := NewHTTPTransport("", map[string]string{"b": "http://x"}); err == nil {
		t.Fatal("a transport with no token was accepted")
	}
	if _, err := NewHTTPTransport("t", map[string]string{"b": "node-b:6080"}); err == nil {
		t.Fatal("a peer address without a scheme was accepted")
	}
	tr, err := NewHTTPTransport("t", map[string]string{"b": "http://127.0.0.1:1"})
	tr.NodeID = "a"
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tr.RequestVote(context.Background(), "z", 1); err == nil {
		t.Fatal("a vote to an unconfigured peer was attempted")
	}
}

// The reply body is bounded, so a misbehaving peer cannot make a leader read an
// unbounded body during an election.
func TestHTTPTransportRejectsAnOversizedReply(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// A well-formed prefix followed by junk past the limit.
		_, _ = w.Write([]byte(`{"term":1,"granted":true,"reason":"`))
		big := make([]byte, 200<<10)
		for i := range big {
			big[i] = 'x'
		}
		_, _ = w.Write(big)
	}))
	defer srv.Close()
	tr, err := NewHTTPTransport("t", map[string]string{"b": srv.URL})
	tr.NodeID = "a"
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tr.RequestVote(context.Background(), "b", 1); err == nil {
		t.Fatal("an oversized reply was accepted")
	}
}

var _ = json.Marshal

// A transport without a node id cannot ask for a vote: the peer would have no
// candidate to record. Failing here is better than sending a request the peer
// silently refuses, which would look like an unreachable node.
func TestHTTPTransportRequiresANodeID(t *testing.T) {
	tr, err := NewHTTPTransport("t", map[string]string{"b": "http://127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tr.RequestVote(context.Background(), "b", 1); err == nil {
		t.Fatal("a vote request without a node id was attempted")
	}
	if err := tr.Acknowledge(context.Background(), "b", 1, 1); err == nil {
		t.Fatal("an acknowledgement without a node id was attempted")
	}
}
