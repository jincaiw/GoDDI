package ha

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/jincaiw/GoDDI/internal/facts"
)

// ErrStaleEpoch reports that the peer carries a higher Owner Epoch, so this
// node has been superseded and may not act as the authoritative writer.
var ErrStaleEpoch = errors.New("ha: a newer owner epoch supersedes this node")

// Protocol is the version of the peer wire format. It is carried in the
// handshake so that two nodes running different builds refuse each other
// instead of exchanging frames one of them reads as something else.
const Protocol = 3

// maxFrameBytes bounds one frame on the wire.
//
// The largest frame in this protocol is a snapshot. The capacity this release
// declares is 20,000 leases, and a lease row serialises to a few hundred bytes,
// so a full snapshot is a few megabytes. The bound is set several times above
// that so that a legitimate snapshot is never the thing that fails, while a
// peer that announces a gigabyte is refused before anything is allocated for
// it. A frame cap that can be raised from the other end of a socket is a
// memory-exhaustion handle.
const maxFrameBytes = 32 << 20 // 32 MiB

// FrameType names a message on the peer channel.
type FrameType string

const (
	// FrameHello opens a connection. It carries the sender's identity and its
	// watermarks, and the token on the side that dialled.
	FrameHello FrameType = "hello"
	// FrameSnapshot is the whole mirror, taken at one sequence. It is sent by
	// the primary on every new connection and starts a facts snapshot transfer.
	FrameSnapshot FrameType = "snapshot"
	// FrameFactsChunk carries one bounded facts outbox chunk belonging to the
	// active full snapshot or incremental facts transfer ID.
	FrameFactsChunk FrameType = "facts_chunk"
	// FrameSnapshotEnd carries the complete facts manifest. The standby applies
	// the lease and facts snapshot only after validating it.
	FrameSnapshotEnd FrameType = "snapshot_end"
	// FrameFactsDeltaStart declares a bounded live facts suffix. Seq is the
	// peer's base watermark and FactsSeq is the sender's high water.
	FrameFactsDeltaStart FrameType = "facts_delta_start"
	// FrameFactsDeltaEnd closes a verified live facts suffix.
	FrameFactsDeltaEnd FrameType = "facts_delta_end"
	// FrameOps is a batch of lease changes in sequence order.
	FrameOps FrameType = "ops"
	// FrameApplied is the standby's confirmation: everything up to Seq is
	// durably in its store.
	FrameApplied FrameType = "applied"
	// FrameStaleEpoch tells a peer that this node owns a newer Owner Epoch, so
	// the peer is a stale writer. It is the only way a node that was promoted
	// can tell an old primary (which cannot observe the promotion) that its
	// write authority is gone. Receiving it must fence, not retry.
	FrameStaleEpoch FrameType = "stale_epoch"
	// FramePing is the primary asking its peer to confirm. The reply is a
	// FrameApplied rather than a bare acknowledgement, so that a quiet pair
	// still refreshes the primary's view of how far along the mirror is.
	FramePing FrameType = "ping"
)

// Watermarks is what a node reports about how far along it is.
//
// AppliedSeq is "what I have durably". AckedSeq is "what I know my peer has
// durably". They are both facts, and they are the only facts that count: a
// node that has applied everything it was sent knows nothing about what it
// was not sent, and the difference between the two numbers is exactly the set
// of promises that may exist on one side and not the other.
type Watermarks struct {
	NodeID string `json:"node_id"`
	// Epoch is the sender's persisted Owner Epoch. A node that sees a higher
	// epoch than its own has been superseded by a newer owner and must not
	// keep promising addresses.
	Epoch           int64  `json:"epoch"`
	Role            string `json:"role"`
	AppliedSeq      int64  `json:"applied_seq"`
	AckedSeq        int64  `json:"acked_seq"`
	FactsAppliedSeq int64  `json:"facts_applied_seq"`
	FactsAckedSeq   int64  `json:"facts_acked_seq"`
	UptimeMS        int64  `json:"uptime_ms"`
	// Priority is the sender's configured tie-break. It travels so the other
	// side can tell whether it is the higher-priority node before promoting
	// itself: without it, two standbys in a symmetric partition both believe
	// they are entitled to take over and the pair ends up with two authors.
	// An older peer omits it and reads as 0.
	Priority int `json:"priority,omitempty"`
}

// Frame is one message. The optional fields are not a union by accident: each
// frame type uses the subset it needs, and a field that is present on the wrong
// type is ignored rather than acted on.
type Frame struct {
	Type     FrameType `json:"type"`
	Protocol int       `json:"protocol,omitempty"`
	// Token is set on the dialling side's hello and nowhere else.
	Token string `json:"token,omitempty"`
	// Watermarks accompanies hello.
	Watermarks *Watermarks `json:"watermarks,omitempty"`
	// Seq is the lease watermark on snapshot/ops/applied frames, and the base
	// facts cursor on FrameFactsDeltaStart. FactsSeq on ops advertises the
	// primary's current facts high water even before its delta is applied.
	Seq    int64      `json:"seq,omitempty"`
	Leases []LeaseRow `json:"leases,omitempty"`
	// SnapshotID and FactsSeq are set on FrameSnapshot; FactsSeq is the
	// allocator high water from the same database read transaction.
	SnapshotID string `json:"snapshot_id,omitempty"`
	FactsSeq   int64  `json:"facts_seq,omitempty"`
	// FactsChunk is set only on FrameFactsChunk; FactsManifest only on
	// FrameSnapshotEnd. A frame's unrelated optional fields are rejected by the
	// protocol handler before any snapshot mutation.
	FactsChunk    *facts.ReplicaSnapshotChunk    `json:"facts_chunk,omitempty"`
	FactsManifest *facts.ReplicaSnapshotManifest `json:"facts_manifest,omitempty"`
	// Nonce and SentAt (unix ms) are set on hello only when the channel uses
	// TLS, and validated on receipt to bound handshake replay. Omitted on the
	// legacy plaintext path for backwards compatibility.
	Nonce  string `json:"nonce,omitempty"`
	SentAt int64  `json:"sent_at,omitempty"`
	// Epoch is set on FrameStaleEpoch: the sender's Owner Epoch, which is
	// newer than the receiver's. It is informational; the receiver fences.
	Epoch int64 `json:"epoch,omitempty"`
}

// maxHandshakeSkew bounds how far a hello's timestamp may be from local time.
const maxHandshakeSkew = 5 * time.Minute

// newHelloNonce returns a fresh random nonce and the current unix-ms time.
func newHelloNonce() (string, int64) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// Fall back to the clock if the RNG is unavailable; the TLS channel
		// already authenticates, this only bounds replay.
		return fmt.Sprintf("t%d", time.Now().UnixNano()), time.Now().UnixMilli()
	}
	return hex.EncodeToString(b[:]), time.Now().UnixMilli()
}

// validateHelloFreshness rejects a hello whose anti-replay fields are missing
// or outside the allowed clock skew.
func validateHelloFreshness(f Frame) error {
	if f.Nonce == "" || len(f.Nonce) < 16 || f.SentAt == 0 {
		return errors.New("ha: hello is missing a valid anti-replay nonce/timestamp")
	}
	skew := time.Since(time.UnixMilli(f.SentAt))
	if skew > maxHandshakeSkew || skew < -maxHandshakeSkew {
		return fmt.Errorf("ha: hello timestamp %s outside allowed skew %s", skew.Round(time.Millisecond), maxHandshakeSkew)
	}
	return nil
}

// LeaseRow is one lease as it travels between the nodes.
//
// It is a plain struct rather than a shared domain type for the same reason
// LeaseObserver's parameters are primitives: the peer channel must be able to
// carry what a lease is without either side importing the other's model, so
// that a change to a lease's Go representation is not silently a change to a
// wire format.
type LeaseRow struct {
	ID         string `json:"id"`
	ScopeID    string `json:"scope_id"`
	IPAddress  string `json:"ip_address"`
	MACAddress string `json:"mac_address"`
	Hostname   string `json:"hostname"`
	ClientID   string `json:"client_id"`
	LeaseStart string `json:"lease_start"`
	LeaseEnd   string `json:"lease_end"`
	Status     string `json:"status"`
	LastSeen   string `json:"last_seen"`
	Generation int64  `json:"generation"`
	// XID ties an offer hold to the transaction that created it. A replica
	// that dropped it could not withdraw the right hold when a client selects
	// another server, so it travels with the row.
	XID string `json:"xid"`
}

// leaseColumns is the column order every statement in this package uses. It is
// one list rather than one per statement because a mismatch between an INSERT's
// column list and its VALUES is invisible to the compiler and to SQLite.
var leaseColumns = []string{
	"id", "scope_id", "ip_address", "mac_address", "hostname", "client_id",
	"lease_start", "lease_end", "status", "last_seen", "generation", "xid",
}

func (l LeaseRow) values() []any {
	return []any{
		l.ID, l.ScopeID, l.IPAddress, l.MACAddress, l.Hostname, l.ClientID,
		l.LeaseStart, l.LeaseEnd, l.Status, l.LastSeen, l.Generation, l.XID,
	}
}

// Protocol errors. They are distinct values rather than formatted strings so
// that the caller can decide whether to retry, and so that a test can assert
// on which one happened.
var (
	// ErrAuthFailed means the peer did not present the shared token.
	ErrAuthFailed = errors.New("ha: peer failed authentication")
	// ErrProtocolMismatch means the peer speaks a different wire version.
	ErrProtocolMismatch = errors.New("ha: peer speaks a different protocol version")
	// ErrRoleMismatch means the peer is not the role this node expects. Two
	// primaries must never exchange lease facts: each would conclude the other
	// is a mirror and neither would stop serving.
	ErrRoleMismatch = errors.New("ha: peer is not the role this node expects")
	// ErrFrameTooLarge means the peer announced a frame beyond the cap.
	ErrFrameTooLarge  = errors.New("ha: peer announced a frame larger than the limit")
	ErrMalformedFrame = errors.New("ha: malformed peer frame")
)

func (f Frame) validate() error {
	malformed := func(reason string) error { return fmt.Errorf("%w: %s frame: %s", ErrMalformedFrame, f.Type, reason) }
	if f.Seq < 0 || f.FactsSeq < 0 {
		return malformed("negative sequence")
	}
	switch f.Type {
	case FrameHello:
		if f.Protocol <= 0 || f.Watermarks == nil || f.SnapshotID != "" || f.FactsChunk != nil || f.FactsManifest != nil || len(f.Leases) != 0 || f.Seq != 0 || f.FactsSeq != 0 {
			return malformed("invalid handshake fields")
		}
	case FrameSnapshot:
		if f.SnapshotID == "" || len(f.SnapshotID) > 128 || f.Protocol != 0 || f.Token != "" || f.Watermarks != nil || f.FactsChunk != nil || f.FactsManifest != nil {
			return malformed("invalid snapshot fields")
		}
	case FrameFactsChunk:
		if f.SnapshotID == "" || f.FactsChunk == nil || f.FactsManifest != nil || len(f.Leases) != 0 || f.Protocol != 0 || f.Token != "" || f.Watermarks != nil || f.Seq != 0 || f.FactsSeq != 0 {
			return malformed("invalid facts chunk fields")
		}
	case FrameSnapshotEnd:
		if f.SnapshotID == "" || f.FactsManifest == nil || f.FactsChunk != nil || len(f.Leases) != 0 || f.Protocol != 0 || f.Token != "" || f.Watermarks != nil || f.Seq != 0 || f.FactsSeq != 0 {
			return malformed("invalid snapshot end fields")
		}
	case FrameFactsDeltaStart:
		if f.SnapshotID == "" || len(f.SnapshotID) > 128 || f.FactsSeq <= f.Seq || f.Protocol != 0 || f.Token != "" || f.Watermarks != nil || len(f.Leases) != 0 || f.FactsChunk != nil || f.FactsManifest != nil {
			return malformed("invalid facts delta start fields")
		}
	case FrameFactsDeltaEnd:
		if f.SnapshotID == "" || f.FactsManifest == nil || f.FactsChunk != nil || len(f.Leases) != 0 || f.Protocol != 0 || f.Token != "" || f.Watermarks != nil || f.Seq != 0 || f.FactsSeq != 0 {
			return malformed("invalid facts delta end fields")
		}
	case FrameOps:
		if f.Protocol != 0 || f.Token != "" || f.Watermarks != nil || f.SnapshotID != "" || f.FactsChunk != nil || f.FactsManifest != nil {
			return malformed("invalid operations fields")
		}
	case FrameApplied, FramePing:
		if f.Protocol != 0 || f.Token != "" || f.Watermarks != nil || f.SnapshotID != "" || len(f.Leases) != 0 || f.FactsChunk != nil || f.FactsManifest != nil {
			return malformed("invalid watermark fields")
		}
	default:
		return malformed("unknown frame type")
	}
	return nil
}

func writeFrame(w io.Writer, f Frame) error {
	if err := f.validate(); err != nil {
		return err
	}
	body, err := json.Marshal(f)
	if err != nil {
		return fmt.Errorf("ha: encoding a %s frame: %w", f.Type, err)
	}
	if len(body) > maxFrameBytes {
		return fmt.Errorf("ha: a %s frame of %d bytes exceeds the %d byte limit",
			f.Type, len(body), maxFrameBytes)
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(body)))
	if _, err := w.Write(hdr[:]); err != nil {
		return fmt.Errorf("ha: writing a %s frame header: %w", f.Type, err)
	}
	if _, err := w.Write(body); err != nil {
		return fmt.Errorf("ha: writing a %s frame: %w", f.Type, err)
	}
	return nil
}

func readFrame(r io.Reader, limit int) (Frame, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return Frame{}, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if limit <= 0 || n > uint32(limit) {
		return Frame{}, fmt.Errorf("%w: %d bytes", ErrFrameTooLarge, n)
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		return Frame{}, fmt.Errorf("ha: reading a frame body: %w", err)
	}
	var f Frame
	if err := json.Unmarshal(body, &f); err != nil {
		return Frame{}, fmt.Errorf("ha: decoding a frame: %w", err)
	}
	if err := f.validate(); err != nil {
		return Frame{}, err
	}
	return f, nil
}
