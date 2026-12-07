package config

import (
	"strings"
	"testing"
)

// Membership parsing is the one place a voter can be silently lost. Every case
// here is a membership that would look fine at a glance and fail at election
// time.
func TestClusterCoordMembershipParsing(t *testing.T) {
	for _, tc := range []struct {
		name    string
		members string
		want    []MemberSpec
		wantErr string
	}{
		{"three nodes with a witness", "a,b,c:witness", []MemberSpec{{ID: "a"}, {ID: "b"}, {ID: "c", Witness: true}}, ""},
		{"single node", "solo", []MemberSpec{{ID: "solo"}}, ""},
		{"spaces are tolerated", " a , b , c:witness ", []MemberSpec{{ID: "a"}, {ID: "b"}, {ID: "c", Witness: true}}, ""},
		{"empty entry", "a,,b", nil, "empty entry"},
		{"duplicate id", "a,b,a", nil, "twice"},
		{"unknown role", "a,b,c:observer", nil, "unknown role"},
		{"empty", "   ", nil, "required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ClusterCoordConfig{Members: tc.members}.ParseMembers()
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want one containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("got %d members, want %d", len(got), len(tc.want))
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("member %d = %+v, want %+v", i, got[i], tc.want[i])
				}
			}
		})
	}
}

// A disabled coordinator must not validate anything: every existing single-node
// deployment has an empty cluster_coord section and must keep starting.
func TestClusterCoordDisabledNeedsNothing(t *testing.T) {
	if err := (ClusterCoordConfig{}).Validate(); err != nil {
		t.Fatalf("a disabled coordinator must not require configuration: %v", err)
	}
	if (ClusterCoordConfig{}).CannotAutoElect() {
		t.Fatal("a disabled coordinator must not report an election limitation")
	}
}

// An enabled coordinator must name itself and include itself, or it would run an
// election it can never win.
func TestClusterCoordEnabledRequiresSelfInMembership(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cfg     ClusterCoordConfig
		wantErr string
	}{
		{"no node id", ClusterCoordConfig{Enabled: true, Members: "a,b,c:witness"}, "node_id is required"},
		{"not a member", ClusterCoordConfig{Enabled: true, NodeID: "z", Members: "a,b,c:witness"}, "not in cluster_coord.members"},
		{"witness only", ClusterCoordConfig{Enabled: true, NodeID: "a", Members: "a:witness,b:witness"}, "no data node"},
		{"negative timeout", ClusterCoordConfig{Enabled: true, NodeID: "a", Members: "a,b,c:witness", ElectionTimeoutSeconds: -1}, "must not be negative"},
		{"valid", ClusterCoordConfig{Enabled: true, NodeID: "a", Members: "a,b,c:witness", Peers: "b=http://node-b:6080", PeerToken: "shared-token-0123456789"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.Validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want one containing %q", err, tc.wantErr)
			}
		})
	}
}

// A two-node membership is accepted -- ADR-0005 §3 allows it -- but it must
// report that it cannot elect on its own, so the limitation is stated at startup
// rather than discovered during an outage.
func TestTwoNodeMembershipIsAcceptedButCannotAutoElect(t *testing.T) {
	cfg := ClusterCoordConfig{Enabled: true, NodeID: "a", Members: "a,b", Peers: "b=http://node-b:6080", PeerToken: "shared-token-0123456789"}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("a two-node membership must be accepted: %v", err)
	}
	if !cfg.CannotAutoElect() {
		t.Fatal("a two-node membership must report that it cannot auto-elect")
	}
	if (ClusterCoordConfig{Enabled: true, NodeID: "a", Members: "a,b,c:witness", Peers: "b=http://node-b:6080", PeerToken: "t"}).CannotAutoElect() {
		t.Fatal("a three-member membership can auto-elect and must not be reported as unable")
	}
}

// Defaults are the documented ones, so an operator who sets only the membership
// gets predictable timing.
func TestClusterCoordDefaults(t *testing.T) {
	cfg := ClusterCoordConfig{}
	if got := cfg.ElectionTimeout().Seconds(); got != 10 {
		t.Fatalf("default election timeout = %vs, want 10s", got)
	}
	if got := cfg.HeartbeatInterval().Seconds(); got != 2 {
		t.Fatalf("default heartbeat = %vs, want 2s", got)
	}
	cfg = ClusterCoordConfig{ElectionTimeoutSeconds: 30, HeartbeatIntervalSeconds: 5}
	if got := cfg.ElectionTimeout().Seconds(); got != 30 {
		t.Fatalf("configured election timeout = %vs, want 30s", got)
	}
	if got := cfg.HeartbeatInterval().Seconds(); got != 5 {
		t.Fatalf("configured heartbeat = %vs, want 5s", got)
	}
}

// A multi-node membership must have an address for every peer and a token, or the
// coordinator would be running an election over a channel that does not exist.
func TestClusterCoordPeersAreRequiredForEveryMember(t *testing.T) {
	base := ClusterCoordConfig{Enabled: true, NodeID: "a", Members: "a,b,c:witness"}
	if err := base.Validate(); err == nil {
		t.Fatal("a membership with no peer addresses was accepted")
	}
	withPeers := base
	withPeers.Peers = "b=http://node-b:6080"
	if err := withPeers.Validate(); err == nil {
		t.Fatal("peers without a token were accepted")
	}
	withPeers.PeerToken = "shared-token-0123456789"
	if err := withPeers.Validate(); err != nil {
		t.Fatalf("a complete peer configuration was refused: %v", err)
	}
	// A witness needs no address: it votes but holds no configuration.
	missing := base
	missing.Peers = "c=http://node-c:6080"
	missing.PeerToken = "shared-token-0123456789"
	if err := missing.Validate(); err == nil {
		t.Fatal("a data member with no address was accepted")
	}
}

// Peer parsing refuses a malformed entry rather than skipping it.
func TestClusterCoordPeerParsing(t *testing.T) {
	got, err := (ClusterCoordConfig{Peers: " b = http://node-b:6080 , c=http://node-c:6080 "}).ParsePeers()
	if err != nil {
		t.Fatalf("parsing: %v", err)
	}
	if got["b"] != "http://node-b:6080" || got["c"] != "http://node-c:6080" {
		t.Fatalf("parsed = %v", got)
	}
	for _, bad := range []string{"b", "=http://x", "b=", "b=http://x,,c=http://y", "b=http://x,b=http://y"} {
		if _, err := (ClusterCoordConfig{Peers: bad}).ParsePeers(); err == nil {
			t.Fatalf("peers %q was accepted", bad)
		}
	}
}
