package config

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// ClusterCoordConfig configures the ADR-0005 publish coordinator.
//
// It is off by default. A single-node deployment has no second writer to fence
// against, and turning an election loop on for it would add a failure mode
// without adding a guarantee. The coordinator exists for the deployment that
// declares more than one node, and only that deployment should pay for it.
type ClusterCoordConfig struct {
	// Enabled turns the coordinator on. When false, configuration publishing
	// behaves exactly as it did before this feature existed.
	Enabled bool `yaml:"enabled" json:"enabled"`
	// NodeID is this node's identity in Members. Required when enabled.
	NodeID string `yaml:"node_id" json:"node_id"`
	// Members is the fixed voting membership, comma separated, as
	// "id" or "id:witness". A witness votes and never authors or stores
	// configuration.
	Members string `yaml:"members" json:"members"`
	// ElectionTimeoutSeconds is how long a follower waits without a leader
	// before contesting, and how long a leader may go without a quorum
	// acknowledgement before it stops authorizing. Default 10.
	ElectionTimeoutSeconds int `yaml:"election_timeout_seconds" json:"election_timeout_seconds"`
	// HeartbeatIntervalSeconds is the leader's lease renewal interval.
	// Default 2.
	HeartbeatIntervalSeconds int `yaml:"heartbeat_interval_seconds" json:"heartbeat_interval_seconds"`
	// Peers maps a member id to its base URL, comma separated, as
	// "node-b=http://node-b:6080". Required when the membership has more than
	// one member: without a peer address there is no channel to count votes
	// over, and a coordinator with no channel would elect itself.
	Peers string `yaml:"peers" json:"peers"`
	// PeerToken authorises the peer endpoints. Both nodes must share it. It is
	// readable from the environment so it does not have to be written into
	// config.yaml.
	PeerToken string `yaml:"peer_token" json:"peer_token"`
}

// MemberSpec is one parsed membership entry.
type MemberSpec struct {
	ID      string
	Witness bool
}

// ParseMembers splits the membership string.
//
// An empty entry, a duplicate id or an unknown suffix is refused rather than
// skipped: a membership that silently loses a voter is a membership that
// silently loses its majority, and that failure would show up as a leader that
// cannot be elected at the worst possible moment.
func (c ClusterCoordConfig) ParseMembers() ([]MemberSpec, error) {
	raw := strings.TrimSpace(c.Members)
	if raw == "" {
		return nil, errors.New("cluster_coord.members is required when the coordinator is enabled")
	}
	seen := make(map[string]bool)
	var out []MemberSpec
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, fmt.Errorf("cluster_coord.members contains an empty entry: %q", c.Members)
		}
		id := part
		witness := false
		if i := strings.Index(part, ":"); i >= 0 {
			id = strings.TrimSpace(part[:i])
			suffix := strings.TrimSpace(part[i+1:])
			switch suffix {
			case "witness":
				witness = true
			default:
				return nil, fmt.Errorf("cluster_coord.members entry %q has an unknown role %q (only \"witness\" is accepted)", part, suffix)
			}
		}
		if id == "" {
			return nil, fmt.Errorf("cluster_coord.members entry %q has no id", part)
		}
		if seen[id] {
			return nil, fmt.Errorf("cluster_coord.members lists %q twice", id)
		}
		seen[id] = true
		out = append(out, MemberSpec{ID: id, Witness: witness})
	}
	return out, nil
}

// Validate refuses a membership that cannot work before the process starts.
func (c ClusterCoordConfig) Validate() error {
	if !c.Enabled {
		return nil
	}
	if strings.TrimSpace(c.NodeID) == "" {
		return errors.New("cluster_coord.node_id is required when the coordinator is enabled")
	}
	if c.ElectionTimeoutSeconds < 0 {
		return errors.New("cluster_coord.election_timeout_seconds must not be negative")
	}
	if c.HeartbeatIntervalSeconds < 0 {
		return errors.New("cluster_coord.heartbeat_interval_seconds must not be negative")
	}
	members, err := c.ParseMembers()
	if err != nil {
		return err
	}
	found := false
	dataNodes := 0
	for _, m := range members {
		if m.ID == c.NodeID {
			found = true
		}
		if !m.Witness {
			dataNodes++
		}
	}
	if !found {
		return fmt.Errorf("cluster_coord.node_id %q is not in cluster_coord.members", c.NodeID)
	}
	if dataNodes == 0 {
		return errors.New("cluster_coord.members has no data node; a witness-only membership has nothing to author")
	}
	peers, err := c.ParsePeers()
	if err != nil {
		return err
	}
	for _, m := range members {
		if m.ID == c.NodeID || m.Witness {
			continue
		}
		if _, ok := peers[m.ID]; !ok {
			return fmt.Errorf("cluster_coord.peers has no address for member %q; a peer with no channel cannot be asked for a vote, and skipping it would shrink the majority", m.ID)
		}
	}
	if len(peers) > 0 && strings.TrimSpace(c.PeerToken) == "" {
		return errors.New("cluster_coord.peer_token is required when peers are configured; without it there is no way to tell a peer from an intruder")
	}
	return nil
}

// CannotAutoElect reports the two-node case.
//
// ADR-0005 §3 allows a two-node deployment but says it must not elect on its
// own: two nodes cannot form a majority when one is gone, so the only safe
// recovery is explicit fencing plus an operator takeover. The deployment is
// accepted -- refusing it would contradict the ADR -- and the limitation is
// reported at startup so it is a stated property rather than a surprise during
// an outage.
func (c ClusterCoordConfig) CannotAutoElect() bool {
	if !c.Enabled {
		return false
	}
	members, err := c.ParseMembers()
	if err != nil {
		return false
	}
	return len(members) == 2
}

// ParsePeers splits the peer map.
//
// A malformed entry is refused rather than skipped: silently dropping a voter
// changes the majority, and a majority smaller than the operator configured is
// how two leaders get elected.
func (c ClusterCoordConfig) ParsePeers() (map[string]string, error) {
	raw := strings.TrimSpace(c.Peers)
	if raw == "" {
		return nil, nil
	}
	out := make(map[string]string)
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, fmt.Errorf("cluster_coord.peers contains an empty entry: %q", c.Peers)
		}
		eq := strings.Index(part, "=")
		if eq <= 0 || eq == len(part)-1 {
			return nil, fmt.Errorf("cluster_coord.peers entry %q must be id=url", part)
		}
		id := strings.TrimSpace(part[:eq])
		url := strings.TrimSpace(part[eq+1:])
		if id == "" || url == "" {
			return nil, fmt.Errorf("cluster_coord.peers entry %q must be id=url", part)
		}
		if _, dup := out[id]; dup {
			return nil, fmt.Errorf("cluster_coord.peers lists %q twice", id)
		}
		out[id] = url
	}
	return out, nil
}

// ElectionTimeout is the configured timeout, defaulting to 10 seconds.
func (c ClusterCoordConfig) ElectionTimeout() time.Duration {
	if c.ElectionTimeoutSeconds <= 0 {
		return 10 * time.Second
	}
	return time.Duration(c.ElectionTimeoutSeconds) * time.Second
}

// HeartbeatInterval is the configured interval, defaulting to 2 seconds.
func (c ClusterCoordConfig) HeartbeatInterval() time.Duration {
	if c.HeartbeatIntervalSeconds <= 0 {
		return 2 * time.Second
	}
	return time.Duration(c.HeartbeatIntervalSeconds) * time.Second
}
