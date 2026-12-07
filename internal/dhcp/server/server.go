package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/jincaiw/GoDDI/internal/dhcp/ackattempt"
	"github.com/jincaiw/GoDDI/internal/dhcp/lease"
	"github.com/jincaiw/GoDDI/internal/dhcp/option"
	"github.com/jincaiw/GoDDI/internal/dhcp/reservation"
	"github.com/jincaiw/GoDDI/internal/dhcp/scope"
	"github.com/jincaiw/GoDDI/internal/metrics"
	"golang.org/x/net/ipv4"

	"github.com/jincaiw/GoDDI/internal/config"
	dhcpinternal "github.com/jincaiw/GoDDI/internal/dhcp"
)

// Server represents a DHCPv4 server.
type Server struct {
	scopeMgr    *scope.Manager
	leaseMgr    LeaseStore
	reservMgr   *reservation.Manager
	optionMgr   *option.Manager
	eventLogger *dhcpinternal.EventLogger

	interfaces []string
	// trustedRelays are the relay-agent addresses this server will serve. Nil
	// means no restriction, which is what a deployment with no relays needs.
	trustedRelays []*net.IPNet
	// relayAllowListBroken records that the operator supplied a relay list
	// that could not be read in full. The restrictive reading is the right
	// one: an allowlist that failed to load must not behave like no allowlist
	// at all. Directly attached clients are unaffected -- this setting has
	// nothing to say about them.
	relayAllowListBroken bool
	listeners            []net.PacketConn
	serverIPs            map[string]net.IP // interface -> server IP

	// renewOutOfPoolPolicy is set from config.DHCPConfig.RenewOutOfPoolPolicy.
	// The zero value is "allow", which is also the configured default, so a
	// Server built without the setter keeps the historical behaviour.
	renewOutOfPoolPolicy string

	// scopeProjectionGuard, when set, is a fail-closed pre-allocation check
	// (D-09, opt-in via dhcp.require_ipam_projection). Nil keeps the default
	// behaviour unchanged.
	scopeProjectionGuard func(scopeID, subnet string) error

	// request admission is deliberately bounded: a slow lease database must not
	// let an unbounded number of packets accumulate in memory. A full queue
	// drops the packet silently from the protocol's point of view; the client
	// retries, while the drop is visible to operators through metrics.
	requestQueue chan dhcpRequest
	workers      int
	queueOnce    sync.Once
	workerWG     sync.WaitGroup
	admissionMu  sync.Mutex
	started      bool

	// leaseObserver is told about every lease state change. It is optional:
	// when it is nil the data plane still works, because an IPAM view that is
	// behind is a reporting problem, not a reason to refuse a client its
	// address.
	leaseObserver LeaseObserver

	// leaseReplicator is the second copy a binding must reach before the
	// client is told it holds an address. Nil means there is no second copy,
	// which is the single-node case and behaves exactly as it did before this
	// hook existed.
	leaseReplicator LeaseReplicator

	// ackAttempts records the durable attempt behind each ACK. A nil recorder
	// keeps the previous behaviour, which is what the SQLite path used before
	// the send bound existed.
	ackAttempts AckAttemptRecorder

	// permitGate hands out and revokes the right to write a reply. A nil gate
	// keeps the previous behaviour, where the only check was the authorization
	// guard consulted immediately before the write.
	permitGate    *SendPermitGate
	pendingPermit *SendPermit

	// ackDeadlines carries the send bound from the handler that committed the
	// lease to the socket write, keyed by the transaction the ACK answers.
	// Without this the bound would be lost between the two, and a blocked
	// socket could still emit a late ACK.
	ackDeadlineMu sync.Mutex
	ackDeadlines  map[string]time.Time

	// durableGate is optional during the staged migration. When configured, a
	// binding must cross the WAL durable boundary before an ACK is built. The
	// default SQLite constructor leaves it nil and retains the existing path.
	durableGate DurableLeaseGate

	// sendGuard is an optional, fail-closed authorization check performed
	// immediately before any DHCP packet is written to the socket. It is the
	// last line of defence for a node whose write authority may have been
	// revoked after the lease was committed; nil preserves the historical
	// single-node behaviour.
	sendGuard func() error

	// startupGate is optional. When configured, Start must complete recovery
	// before binding UDP :67. The default constructor leaves it nil.
	startupGate StartupGate

	// releaseFacts is nil by default. When configured, RELEASE is routed
	// exclusively through the facts caller; a facts failure never falls back to
	// the legacy lease mutation.
	releaseFacts *ReleaseFactsMutationConfig
	leaseFacts   *LeaseFactsMutationConfig

	quit chan struct{}
	wg   sync.WaitGroup

	requestHandler func(dhcpRequest)
	shutdownOnce   sync.Once
}

// Lease actions passed to a LeaseObserver.
const (
	LeaseObservedBind    = "bind"
	LeaseObservedRenew   = "renew"
	LeaseObservedRelease = "release"
	LeaseObservedExpire  = "expire"
	LeaseObservedDecline = "decline"
)

// LeaseObserver is notified when a lease changes state.
//
// The parameters are primitives on purpose. This package must not import the
// IPAM package: the data plane has to keep serving when the control-side code
// is being changed, and B4 separates them into separate processes entirely.
// A concrete implementation satisfies this interface structurally, with no
// shared type and no import in either direction.
type LeaseObserver interface {
	ObserveLease(action, leaseID, scopeID, ip, mac, hostname string) error
}

// ReleaseFactsMutationCaller is the explicit opt-in caller seam for a RELEASE
// mutation that writes the lease and unified facts in one transaction. The
// default DHCP path leaves this unset and continues to use LeaseStore.
type ReleaseFactsMutationCaller interface {
	ReleaseLease(ctx context.Context, eventID, source, spaceID, id string) (*lease.Lease, error)
}

// ReleaseFactsMutationConfig supplies the producer-owned identity inputs. The
// resolver must read the control/IPAM side before the lease transaction starts;
// a missing source, resolver, or space ID fails closed and never falls back to
// the legacy mutation.
type ReleaseFactsMutationConfig struct {
	Caller         ReleaseFactsMutationCaller
	Source         string
	ResolveSpaceID func(scopeID, ip string) (string, error)
}

// LeaseFactsMutationCaller is the transaction writer installed by the DHCP
// owner. Its methods commit lease changes and durable facts together.
type LeaseFactsMutationCaller interface {
	BindLease(context.Context, string, string, string, string, string, string, string, time.Duration) (*lease.Lease, error)
	ActivateLease(context.Context, string, string, string, string, time.Duration) (*lease.Lease, error)
	RenewLease(context.Context, string, string, string, string, time.Duration) (*lease.Lease, error)
	ReleaseLease(context.Context, string, string, string, string) (*lease.Lease, error)
	DeclineLease(context.Context, string, string, string, string, time.Duration) (*lease.Lease, error)
	DeclineTombstone(context.Context, string, string, string, string, string, string, string, time.Duration) (*lease.Lease, error)
	ExpireFactsBatch(context.Context, string, func(*lease.Lease) (string, error)) ([]*lease.Lease, error)
}

// LeaseFactsSequenceReader is implemented by durable facts writers that can
// report the high water committed by a request mutation.
type LeaseFactsSequenceReader interface {
	CurrentSequence(context.Context) (int64, error)
}

// FactsAwareLeaseReplicator confirms both the lease mutation and its durable
// facts event before the DHCP ACK is allowed out.
type FactsAwareLeaseReplicator interface {
	ConfirmFacts(context.Context, *lease.Lease, int64) error
}

// LeaseFactsMutationConfig supplies the writer and a resolver that reads only
// the local DHCP store. ResolveSpaceID must not query the control database.
type LeaseFactsMutationConfig struct {
	Caller         LeaseFactsMutationCaller
	Source         string
	ResolveSpaceID func(scopeID, ip string) (string, error)
}

// SetLeaseObserver installs the observer. It is called once during wiring.
func (s *Server) SetLeaseObserver(o LeaseObserver) { s.leaseObserver = o }

// ReleaseLeaseFromManagement routes a management release through the same
// packet-path lease owner. It is intentionally separate from HandleRelease:
// management callers do not have a DHCP packet, but they must not receive a
// different mutation owner.
func (s *Server) ReleaseLeaseFromManagement(id string) error {
	if s == nil || s.leaseMgr == nil {
		return errors.New("dhcp server: lease mutation owner is unavailable")
	}
	before, err := s.leaseMgr.GetLease(id)
	if err != nil || before == nil {
		if err == nil {
			err = errors.New("lease not found")
		}
		return err
	}
	var released *lease.Lease
	if cfg, spaceID, ok, err := s.resolveLeaseFactSpace(before.ScopeID, before.IPAddress); err != nil {
		return err
	} else if ok {
		released, err = cfg.Caller.ReleaseLease(context.Background(), "", cfg.Source, spaceID, id)
		if err != nil {
			return err
		}
		if released == nil {
			return errors.New("dhcp lease facts mutation: caller returned no released lease")
		}
	} else {
		// A client RELEASE is the holder giving back its own address. An
		// administrator releasing a still-valid commitment is different: the
		// client was told it owns the address until lease_end, so freeing it
		// for somebody else now would break that promise. Retire the binding
		// into quarantine instead, which keeps the address out of the pool for
		// the existing conflict hold window.
		if stillPromised(before.LeaseEnd) {
			if _, err := s.leaseMgr.QuarantineIP(before.ScopeID, before.IPAddress, before.MACAddress); err != nil {
				return err
			}
		} else if err := s.leaseMgr.ReleaseLease(id); err != nil {
			return err
		}
	}
	if released == nil {
		released, err = s.leaseMgr.GetLease(id)
		if err != nil {
			return err
		}
	}
	s.replicateLeaseState(released)
	if released.Status == lease.LeaseStatusConflict {
		s.observeLease(LeaseObservedDecline, released)
	} else {
		s.observeLease(LeaseObservedRelease, released)
	}
	return nil
}

// stillPromised reports whether a lease's original end is in the future. A
// commitment the server already made cannot be cut short by an operator's
// cleanup request without risking two clients using the same address.
func stillPromised(leaseEnd string) bool {
	end, err := time.Parse("2006-01-02T15:04:05Z", leaseEnd)
	if err != nil {
		// An unreadable expiry is not proof that the promise ended. Keep the
		// address quarantined rather than guessing it is safe to reuse.
		return true
	}
	return time.Now().UTC().Before(end)
}

// ExpireLeasesFromDataPlane routes maintenance expiry through the packet-path
// lease owner. A control process may observe a lease replica, but it cannot
// perform expiry by calling the read-only view.
func (s *Server) ExpireLeasesFromDataPlane() ([]*lease.Lease, error) {
	if s == nil || s.leaseMgr == nil {
		return nil, errors.New("dhcp server: lease mutation owner is unavailable")
	}
	if cfg := s.leaseFacts; cfg != nil {
		if cfg.Caller == nil || cfg.ResolveSpaceID == nil || strings.TrimSpace(cfg.Source) == "" {
			return nil, errors.New("dhcp lease facts mutation: caller, source, and local space resolver are required")
		}
		return cfg.Caller.ExpireFactsBatch(context.Background(), cfg.Source, func(l *lease.Lease) (string, error) {
			return cfg.ResolveSpaceID(l.ScopeID, l.IPAddress)
		})
	}
	return s.leaseMgr.ExpireLeases()
}

func (s *Server) resolveLeaseFactSpace(scopeID, ip string) (*LeaseFactsMutationConfig, string, bool, error) {
	cfg := s.leaseFacts
	if cfg == nil {
		return nil, "", false, nil
	}
	if cfg.Caller == nil || cfg.ResolveSpaceID == nil || strings.TrimSpace(cfg.Source) == "" {
		return nil, "", false, errors.New("dhcp lease facts mutation: caller, source, and local space resolver are required")
	}
	spaceID, err := cfg.ResolveSpaceID(scopeID, ip)
	if errors.Is(err, sql.ErrNoRows) {
		slog.Warn("DHCP lease facts omitted because the local IPAM mapping has no space for the address", "scope_id", scopeID, "ip", ip)
		return nil, "", false, nil
	}
	if err != nil {
		return nil, "", false, fmt.Errorf("dhcp lease facts mutation: resolve local space: %w", err)
	}
	if strings.TrimSpace(spaceID) == "" {
		return nil, "", false, errors.New("dhcp lease facts mutation: resolved space ID is empty")
	}
	return cfg, spaceID, true, nil
}

var _ LeaseMutationOwner = (*Server)(nil)
var _ LeaseReader = (*lease.Manager)(nil)

// LeaseReplicator is the second copy a binding has to reach before the client
// is told it holds an address.
//
// It is an interface with two methods, and the server is written so that nil
// means "there is no second copy and there never was", which is the behaviour
// every deployment had before a pair existed. The types are the server's own,
// so the DHCP request path has no dependency on how the second copy is
// implemented -- or whether it is another machine at all.
type LeaseReplicator interface {
	// MayBind reports whether a new binding or a renewal of an existing one
	// may be promised right now.
	MayBind() bool
	// Confirm makes the binding durable on the second copy, or reports why it
	// could not.
	Confirm(ctx context.Context, l *lease.Lease) error
	// Replicate records a lease change without waiting for the second copy.
	// Offers travel this way: a reservation that is lost costs a client one
	// round trip, not an address.
	Replicate(l *lease.Lease)
}

// SetLeaseReplicator installs the second copy. It is called once during wiring.
//
// Nil is the normal case and is not a degraded one: a single node has nothing
// to confirm against, and the request path behaves exactly as it did before
// this hook existed.
func (s *Server) SetLeaseReplicator(r LeaseReplicator) { s.leaseReplicator = r }

// observeLease reports a lease change to the observer.
func (s *Server) observeLease(action string, l *lease.Lease) {
	if l == nil {
		return
	}
	s.observeLeaseFields(action, l.ID, l.ScopeID, l.IPAddress, l.MACAddress, l.Hostname)
}

// observeLeaseFields reports a lease change that has no lease row behind it --
// a DECLINE for an address this server never leased, for instance.
//
// A failure is logged and swallowed. The client's reply is already committed
// and must not be withdrawn because a reporting subsystem is unavailable; the
// reconciler replays missed observations from the lease table afterwards.
func (s *Server) observeLeaseFields(action, leaseID, scopeID, ip, mac, hostname string) {
	if s.leaseObserver == nil {
		return
	}
	// Mapped transitions are durably represented in the facts outbox and are
	// projected by the control-side consumer. Keep the immediate compatibility
	// observer only for legacy or unmapped transitions.
	if _, _, useFacts, err := s.resolveLeaseFactSpace(scopeID, ip); err == nil && useFacts {
		return
	}
	if err := s.leaseObserver.ObserveLease(action, leaseID, scopeID, ip, mac, hostname); err != nil {
		slog.Warn("DHCP: lease observation failed",
			"action", action, "lease_id", leaseID, "ip", ip, "error", err)
	}
}

// replicateLeaseState records a lease change for the second copy, without
// waiting for it.
//
// This is for the changes that are not promises: an offer, a quarantine, a
// release. They are replicated anyway, because a mirror that is missing them
// converges on a state the primary was never in -- and after a takeover, an
// address the primary had quarantined would be handed out as though nothing
// had happened.
//
// A failure costs only the accuracy of the mirror until the next snapshot,
// which is why this is fire-and-forget: nothing here may delay a reply to a
// client.
func (s *Server) replicateLeaseState(l *lease.Lease) {
	if s.leaseReplicator == nil || l == nil {
		return
	}
	s.leaseReplicator.Replicate(l)
}

// replicateLeaseStateAfterRelease re-reads a lease and records its new state
// for the second copy.
//
// The release path is the one place where the row a caller holds is the row as
// it was before the change: ReleaseLease reports success or failure and nothing
// else. Sending the pre-release row would tell the mirror the address is still
// held, which is the exact opposite of what just happened.
func (s *Server) replicateLeaseStateAfterRelease(id string) {
	if s.leaseReplicator == nil || id == "" {
		return
	}
	l, err := s.leaseMgr.GetLease(id)
	if err != nil || l == nil {
		slog.Warn("DHCP: could not re-read a released lease for the second copy",
			"lease_id", id, "error", err)
		return
	}
	s.leaseReplicator.Replicate(l)
}

const (
	defaultRequestQueueCapacity = 256
	defaultRequestWorkers       = 8
	requestProcessingTimeout    = 2 * time.Second
)

type dhcpRequest struct {
	msg       *dhcpv4.DHCPv4
	addr      net.Addr
	conn      net.PacketConn
	ifaceName string
	serverIP  net.IP
}

// dhcpSocket is the UDP socket the server reads from and replies on.
//
// A DHCP reply to a client that has no address yet is a broadcast to
// 255.255.255.255, and on Linux that destination has no route unless the
// packet names the interface and source address it must leave from. A plain
// wildcard socket therefore cannot send it at all ("network is unreachable"),
// and on a multi-homed host it would have no way to choose the right NIC even
// if the kernel allowed it. The same control message answers the second half
// of the problem on the receive path: a packet read from a wildcard socket
// says nothing about which interface it arrived on, so with one shared socket
// and one reader per interface the attribution is whichever goroutine won the
// race -- and the interface decides which scope may answer.
//
// So the socket carries an IPv4 control message in both directions. When the
// underlying connection is not an IPv4 socket (the unit tests use a plain
// loopback UDPConn) pkt is nil and both paths fall back to plain reads and
// writes, which is exactly what those tests exercise.
type dhcpSocket struct {
	net.PacketConn
	pkt *ipv4.PacketConn
	// ifaceIndex maps an interface name to its kernel index, and indexName the
	// other way, so a received control message can be turned into the name the
	// rest of the server already speaks.
	ifaceIndex map[string]int
	indexName  map[int]string
}

// writeTo sends b to dest as if it left ifaceName from src.
func (c *dhcpSocket) writeTo(b []byte, dest net.Addr, ifaceName string, src net.IP) error {
	if c.pkt == nil {
		_, err := c.PacketConn.WriteTo(b, dest)
		return err
	}
	cm := &ipv4.ControlMessage{Src: src}
	if idx, ok := c.ifaceIndex[ifaceName]; ok {
		cm.IfIndex = idx
	}
	_, err := c.pkt.WriteTo(b, cm, dest)
	return err
}

// readFrom returns the packet and the interface it arrived on. The interface
// is empty when the connection cannot report it.
func (c *dhcpSocket) readFrom(b []byte) (int, net.Addr, string, error) {
	if c.pkt == nil {
		n, addr, err := c.PacketConn.ReadFrom(b)
		return n, addr, "", err
	}
	n, cm, addr, err := c.pkt.ReadFrom(b)
	if err != nil {
		return n, addr, "", err
	}
	name := ""
	if cm != nil {
		name = c.indexName[cm.IfIndex]
	}
	return n, addr, name, err
}

// newDHCPSocket wraps a wildcard UDP socket so replies can name their interface
// and source. A connection that is not an IPv4 socket keeps the plain path.
func newDHCPSocket(conn net.PacketConn) net.PacketConn {
	udp, ok := conn.(*net.UDPConn)
	if !ok {
		return conn
	}
	pkt := ipv4.NewPacketConn(udp)
	if err := pkt.SetControlMessage(ipv4.FlagInterface|ipv4.FlagSrc, true); err != nil {
		slog.Warn("DHCP server: the socket cannot report its interface; interface attribution falls back to the configured name",
			"error", err)
		return conn
	}
	index := map[string]int{}
	name := map[int]string{}
	if ifaces, err := net.Interfaces(); err == nil {
		for _, iface := range ifaces {
			index[iface.Name] = iface.Index
			name[iface.Index] = iface.Name
		}
	}
	return &dhcpSocket{PacketConn: conn, pkt: pkt, ifaceIndex: index, indexName: name}
}

// readFromConn reads one packet and reports the interface it arrived on when
// the connection can say.
func readFromConn(conn net.PacketConn, b []byte) (int, net.Addr, string, error) {
	if sock, ok := conn.(*dhcpSocket); ok {
		return sock.readFrom(b)
	}
	n, addr, err := conn.ReadFrom(b)
	return n, addr, "", err
}

// writeResponse sends one reply on conn, binding it to the interface and source
// address it belongs to when the connection supports it.
func writeResponse(conn net.PacketConn, b []byte, dest net.Addr, ifaceName string, src net.IP) error {
	if sock, ok := conn.(*dhcpSocket); ok {
		return sock.writeTo(b, dest, ifaceName, src)
	}
	_, err := conn.WriteTo(b, dest)
	return err
}

// New creates a new DHCP server.
//
// Everything the request path touches -- scopes, leases, reservations, options,
// the event log -- is read and written through one database,
// the data plane's own. The client's reply therefore depends on one file the
// data plane owns, and not on a control-plane database that another process is
// free to restart.
//
// What is deliberately absent is the zone store. Turning a binding into a
// record, and withdrawing it again, is work for the plane that serves the name:
// this server records that the update is owed and moves on, and the consumer on
// the other side applies it. A DHCP process with no DNS role therefore holds no
// handle to a zone table it must not write to.
func New(leaseDB *sql.DB, interfaces []string, eventLogger *dhcpinternal.EventLogger) *Server {
	mgr := lease.NewManager(leaseDB)
	// The hold store writes an address-space fence whenever a binding is
	// confirmed. It is wired here rather than left to the caller because a
	// server that can confirm a binding without fencing the address would
	// quietly hand the same address to a second client.
	mgr.SetHoldStore(lease.NewHoldStore(leaseDB))
	return NewWithLeaseStore(mgr, leaseDB, interfaces, eventLogger)
}

// NewWithLeaseStore constructs a DHCP server with an explicitly supplied
// packet-path lease store. The database is still used by scope, reservation,
// option, and DNS outbox managers. New keeps the existing SQLite-backed
// production behavior; this seam allows a staged store migration without
// changing packet handling or ACK semantics in the first step.
func NewWithLeaseStore(store LeaseStore, leaseDB *sql.DB, interfaces []string, eventLogger *dhcpinternal.EventLogger) *Server {
	if store == nil {
		panic("dhcp server: nil lease store")
	}
	s := &Server{
		scopeMgr:     scope.NewManager(leaseDB),
		leaseMgr:     store,
		reservMgr:    reservation.NewManager(leaseDB),
		optionMgr:    option.NewManager(leaseDB),
		eventLogger:  eventLogger,
		interfaces:   interfaces,
		serverIPs:    make(map[string]net.IP),
		requestQueue: make(chan dhcpRequest, defaultRequestQueueCapacity),
		workers:      defaultRequestWorkers,
		quit:         make(chan struct{}),
	}
	s.requestHandler = func(req dhcpRequest) {
		s.handleMessage(req.msg, req.addr, req.conn, req.ifaceName, req.serverIP)
	}
	return s
}

// SetDurableLeaseGate enables the staged WAL durable boundary for ACKs. It is
// intentionally explicit: the default constructor remains SQLite-compatible
// until the memory store, replay, apply and external durability evidence are
// complete.
// AckAttemptRecorder persists the durable attempt behind an ACK. Recording
// must succeed before the datagram is written: a crash between the two has to
// leave the commitment standing rather than an unrecorded promise.
type AckAttemptRecorder interface {
	RecordAttempt(a ackattempt.Attempt) error
}

// SetAckAttemptRecorder installs the recorder that bounds when an ACK may still
// be sent.
func (s *Server) SetAckAttemptRecorder(r AckAttemptRecorder) { s.ackAttempts = r }

// ackDeadlineKey identifies the transaction an ACK answers. A zero deadline is
// not stored: it means the response carries no commitment.
func ackDeadlineKey(msg *dhcpv4.DHCPv4) string {
	return msg.ClientHWAddr.String() + "/" + msg.TransactionID.String()
}

func (s *Server) setPendingAckDeadline(msg *dhcpv4.DHCPv4, deadline time.Time) {
	if deadline.IsZero() {
		return
	}
	s.ackDeadlineMu.Lock()
	defer s.ackDeadlineMu.Unlock()
	if s.ackDeadlines == nil {
		s.ackDeadlines = make(map[string]time.Time)
	}
	s.ackDeadlines[ackDeadlineKey(msg)] = deadline
}

// takeAckDeadline removes and returns the bound for a transaction. Taking
// rather than reading matters: a retransmission of the same transaction must
// not inherit the first attempt's window.
func (s *Server) takeAckDeadline(msg *dhcpv4.DHCPv4) time.Time {
	s.ackDeadlineMu.Lock()
	defer s.ackDeadlineMu.Unlock()
	if s.ackDeadlines == nil {
		return time.Time{}
	}
	key := ackDeadlineKey(msg)
	deadline, ok := s.ackDeadlines[key]
	if !ok {
		return time.Time{}
	}
	delete(s.ackDeadlines, key)
	return deadline
}

// ackSendMargin is how long after commit an ACK may still go out. A client
// that has not heard back retries, so a reply later than this is worse than
// silence: it may reach a client that has already given the address up.
const ackSendMargin = 2 * time.Second

// recordAckAttempt writes the attempt for a committed ACK and returns the
// moment after which no reply may be sent. A nil recorder returns the zero
// time, meaning "unbounded", which is the pre-existing behaviour.
func (s *Server) recordAckAttempt(l *lease.Lease, duration time.Duration) (time.Time, error) {
	if s.ackAttempts == nil || l == nil {
		return time.Time{}, nil
	}
	a, err := ackattempt.New(l.ID, l.Generation, time.Now().UTC(), duration, ackSendMargin)
	if err != nil {
		return time.Time{}, err
	}
	if err := s.ackAttempts.RecordAttempt(a); err != nil {
		return time.Time{}, err
	}
	return a.LatestSend, nil
}

func (s *Server) SetDurableLeaseGate(gate DurableLeaseGate) {
	s.durableGate = gate
}

// SetSendPermitGate installs the gate that hands out and revokes send permits.
func (s *Server) SetSendPermitGate(g *SendPermitGate) {
	s.admissionMu.Lock()
	defer s.admissionMu.Unlock()
	s.permitGate = g
}

// takePermit acquires the right to write one reply.
//
// A nil gate yields (nil, nil): the deployment has no permit model and writes
// under the pre-existing authorization guard. A fenced gate yields
// ErrSendPermitFenced, which the caller must treat as "stay silent".
func (s *Server) takePermit() (*SendPermit, error) {
	s.admissionMu.Lock()
	gate := s.permitGate
	s.admissionMu.Unlock()
	if gate == nil {
		return nil, nil
	}
	return gate.Acquire()
}

// SetSendAuthorizationGuard installs an optional check consulted immediately
// before every DHCP reply is written (OFFER, ACK, NAK, INFORM). A non-nil
// guard that returns an error makes the server stay silent: no packet is sent,
// and no NAK is generated, because an unauthorized node has nothing to say.
// Leaving it unset keeps the existing deployment behaviour.
func (s *Server) SetSendAuthorizationGuard(fn func() error) {
	s.admissionMu.Lock()
	defer s.admissionMu.Unlock()
	s.sendGuard = fn
}

func (s *Server) sendAuthorization() func() error {
	s.admissionMu.Lock()
	defer s.admissionMu.Unlock()
	return s.sendGuard
}

// SetStartupGate installs an explicit recovery gate. Start will run recovery
// before opening the DHCP socket and will fail closed if recovery is not ready.
// Leaving it unset preserves the current default SQLite startup behavior.
func (s *Server) SetStartupGate(gate StartupGate) {
	s.admissionMu.Lock()
	defer s.admissionMu.Unlock()
	if s.started {
		return
	}
	s.startupGate = gate
}

// SetRenewOutOfPoolPolicy selects how a RENEWING/REBINDING request for an
// unbound, out-of-pool address is answered. Only the two values declared by
// config are accepted; anything else is treated as the safe historical
// default and logged, so a typo can never silently tighten or loosen the
// policy.
func (s *Server) SetRenewOutOfPoolPolicy(policy string) {
	switch policy {
	case "", config.RenewOutOfPoolAllow, config.RenewOutOfPoolExistingBindingOnly:
		if policy == "" {
			policy = config.RenewOutOfPoolAllow
		}
		s.renewOutOfPoolPolicy = policy
	default:
		slog.Warn("DHCP: unknown renew_out_of_pool_policy; keeping the historical allow behaviour", "policy", policy)
		s.renewOutOfPoolPolicy = config.RenewOutOfPoolAllow
	}
}

// SetScopeProjectionGuard installs an optional fail-closed IPAM projection
// check consulted before a binding is committed.
func (s *Server) SetScopeProjectionGuard(fn func(scopeID, subnet string) error) {
	s.scopeProjectionGuard = fn
}

// strictOutOfPoolRenewal reports whether the operator asked to refuse
// RENEWING claims for addresses the pool never allocated.
func (s *Server) strictOutOfPoolRenewal() bool {
	return s.renewOutOfPoolPolicy == config.RenewOutOfPoolExistingBindingOnly
}

// SetTrustedRelays restricts relayed requests to relay agents inside the given
// networks. An empty list removes the restriction: a deployment with no relays
// has nothing to list, and inventing a default would break every existing one.
//
// This is a relay allowlist, not a client one. A client chooses its own MAC
// address, so a MAC list would exclude honest hardware and stop nobody who had
// decided to lie; the relay's giaddr, by contrast, is set by a device the
// operator owns and reaches the server only if that device sent the packet.
func (s *Server) SetTrustedRelays(cidrs []string) {
	networks := make([]*net.IPNet, 0, len(cidrs))
	broken := false
	for _, cidr := range cidrs {
		_, network, err := net.ParseCIDR(cidr)
		if err != nil {
			// Config validation refuses these at startup. If one reaches here
			// anyway, the list it belongs to must not be silently widened: an
			// entry dropped from an allowlist makes the list longer, which is
			// the one direction an access control must never move on its own.
			slog.Error("DHCP: refusing a relay network that cannot be read; relayed requests are refused until it is fixed",
				"entry", cidr, "error", err)
			broken = true
			continue
		}
		networks = append(networks, network)
	}
	s.trustedRelays = networks
	s.relayAllowListBroken = broken
	switch {
	case broken:
		slog.Error("DHCP: the relay allowlist is not in force in full; no relayed request will be served")
	case len(networks) > 0:
		slog.Info("DHCP: serving only these relay agents", "networks", cidrs)
	}
}

// relayIsTrusted reports whether a request may be served.
//
// A request with no giaddr came from a client on a directly attached network,
// and is governed by the interface list rather than by this one. That verdict
// does not depend on the state of the relay allowlist: a typo in a setting
// about relays must not take down the network that has no relays.
func (s *Server) relayIsTrusted(msg *dhcpv4.DHCPv4) bool {
	giaddr := msg.GatewayIPAddr
	if giaddr == nil || giaddr.IsUnspecified() {
		return true
	}
	if s.relayAllowListBroken {
		return false
	}
	if len(s.trustedRelays) == 0 {
		return true
	}
	for _, network := range s.trustedRelays {
		if network.Contains(giaddr) {
			return true
		}
	}
	return false
}

// Start starts the DHCP server.
func (s *Server) Start(ctx context.Context) error {
	s.admissionMu.Lock()
	gate := s.startupGate
	s.admissionMu.Unlock()
	if gate != nil {
		if err := gate.Recover(ctx); err != nil {
			return fmt.Errorf("DHCP startup recovery: %w", err)
		}
		if err := RequireStartupReady(gate); err != nil {
			return err
		}
	}

	// Expire old leases on startup. Bindings that lapsed while the process was
	// down must take their DNS records with them, otherwise a name keeps
	// pointing at an address the pool has already reissued.
	s.sweepExpiredLeases("startup")

	// Determine which interfaces to serve.
	ifaces := s.interfaces
	if len(ifaces) == 0 {
		// Serve on all interfaces.
		allIfaces, err := net.Interfaces()
		if err != nil {
			return fmt.Errorf("failed to list interfaces: %w", err)
		}
		for _, iface := range allIfaces {
			if iface.Flags&net.FlagUp != 0 && iface.Flags&net.FlagLoopback == 0 {
				ifaces = append(ifaces, iface.Name)
			}
		}
	}

	// Start bounded request workers before receive loops can admit packets.
	s.startWorkers()

	// Bind the DHCP socket exactly once. Binding <ip>:67 once per interface is
	// impossible (EADDRINUSE from the second bind on), so one wildcard socket
	// serves every interface and each interface contributes its IPv4 address
	// for DHCP option fields. The socket is wrapped so a reply leaves through
	// the interface it was decided on -- see dhcpSocket for why a plain
	// wildcard socket cannot send a broadcast at all.
	rawConn, err := net.ListenPacket("udp4", "0.0.0.0:67")
	if err != nil {
		return fmt.Errorf("failed to listen on :67: %w", err)
	}
	conn := newDHCPSocket(rawConn)
	s.listeners = append(s.listeners, conn)

	// Register per-interface server IPs and start a receive loop per
	// interface over the shared socket. Concurrent ReadFrom on the same
	// UDP socket is safe; each loop uses its interface's server IP when
	// building replies.
	primaryIP := net.IPv4zero
	for _, ifaceName := range ifaces {
		if err := s.registerInterfaceServerIP(ifaceName); err != nil {
			// A machine normally has interfaces without an IPv4 address with
			// auto-detection (loopback, unused NICs, virtual adapters). That is
			// an expected skip, not a server error: logging it at ERROR makes
			// a healthy deployment look failed. Only the caller that could not
			// bind/listen at all returns an error.
			slog.Warn("DHCP server: skipping interface without a usable IPv4 address", "interface", ifaceName, "error", err)
			continue
		}
		serverIP := s.serverIPs[ifaceName]
		if primaryIP.IsUnspecified() {
			primaryIP = serverIP
		}
		s.wg.Add(1)
		go s.receiveLoop(conn, ifaceName, serverIP)
		slog.Info("DHCP server: serving interface", "interface", ifaceName, "server_ip", serverIP)
	}

	if primaryIP.IsUnspecified() {
		conn.Close()
		return fmt.Errorf("no interfaces available for DHCP listening")
	}

	// Start lease expiry goroutine.
	go s.leaseExpiryLoop()

	slog.Info("DHCP server started", "listeners", len(s.listeners), "interfaces", len(s.serverIPs))
	return nil
}

// registerInterfaceServerIP resolves the interface's primary IPv4 address and
// records it for DHCP option fields.
func (s *Server) registerInterfaceServerIP(ifaceName string) error {
	iface, err := net.InterfaceByName(ifaceName)
	if err != nil {
		return fmt.Errorf("interface %s not found: %w", ifaceName, err)
	}

	addrs, err := iface.Addrs()
	if err != nil {
		return fmt.Errorf("failed to get addresses for %s: %w", ifaceName, err)
	}

	// Find the IPv4 address for this interface.
	var serverIP net.IP
	for _, addr := range addrs {
		ipNet, ok := addr.(*net.IPNet)
		if !ok {
			continue
		}
		ip := ipNet.IP.To4()
		if ip != nil {
			serverIP = ip
			break
		}
	}

	if serverIP == nil {
		return fmt.Errorf("no IPv4 address on interface %s", ifaceName)
	}

	s.serverIPs[ifaceName] = serverIP
	return nil
}

// receiveLoop reads DHCP packets from a connection and processes them.
func (s *Server) receiveLoop(conn net.PacketConn, ifaceName string, serverIP net.IP) {
	// Some process-level tests exercise the receive loop directly rather than
	// through Start. Starting admission here keeps that entry point faithful to
	// production while queueOnce makes the normal Start path idempotent.
	s.startWorkers()
	defer s.wg.Done()

	buf := make([]byte, 1500)

	for {
		select {
		case <-s.quit:
			return
		default:
		}

		conn.SetReadDeadline(time.Now().Add(1 * time.Second))
		n, addr, arrivedOn, err := readFromConn(conn, buf)
		if err != nil {
			if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
				continue
			}
			if s.isStopped() {
				return
			}
			slog.Error("DHCP server: read error", "interface", ifaceName, "error", err)
			continue
		}

		// Parse DHCP packet.
		msg, err := dhcpv4.FromBytes(buf[:n])
		if err != nil {
			slog.Debug("DHCP server: failed to parse packet", "error", err)
			continue
		}

		// The interface the packet arrived on decides which scope may answer,
		// so it must come from the kernel rather than from whichever receive
		// goroutine happened to win the race. The fallback keeps the unit
		// tests' plain loopback sockets working.
		iface := ifaceName
		ip := serverIP
		if arrivedOn != "" {
			iface = arrivedOn
			if known, ok := s.serverIPs[arrivedOn]; ok {
				ip = known
			}
		}

		// Admission is non-blocking. A saturated queue fails closed: the client
		// receives no reply and will retry, while the receive loop keeps reading.
		s.admitRequest(dhcpRequest{msg: msg, addr: addr, conn: conn, ifaceName: iface, serverIP: ip}, iface)
	}
}

func (s *Server) admitRequest(req dhcpRequest, ifaceName string) {
	s.admissionMu.Lock()
	defer s.admissionMu.Unlock()
	if s.isStopped() {
		metrics.RecordDHCPRequestDropped()
		return
	}
	select {
	case s.requestQueue <- req:
		metrics.SetDHCPRequestQueue(len(s.requestQueue), cap(s.requestQueue))
	default:
		metrics.RecordDHCPRequestDropped()
		slog.Warn("DHCP server: request queue full; dropping packet", "interface", ifaceName)
	}
}

func (s *Server) startWorkers() {
	s.admissionMu.Lock()
	s.started = true
	s.admissionMu.Unlock()
	s.queueOnce.Do(func() {
		for i := 0; i < s.workers; i++ {
			s.workerWG.Add(1)
			go s.requestWorker()
		}
		metrics.SetDHCPRequestQueue(0, cap(s.requestQueue))
	})
}

func (s *Server) requestWorker() {
	defer s.workerWG.Done()
	for {
		select {
		case <-s.quit:
			return
		case req := <-s.requestQueue:
			if req.msg == nil {
				continue
			}
			started := time.Now()
			metrics.AddDHCPRequestInflight(1)
			if s.requestHandler != nil {
				s.requestHandler(req)
			} else {
				s.handleMessage(req.msg, req.addr, req.conn, req.ifaceName, req.serverIP)
			}
			metrics.AddDHCPRequestInflight(-1)
			elapsed := time.Since(started)
			metrics.RecordDHCPRequestDuration(elapsed)
			if elapsed > 2*time.Second {
				metrics.RecordDHCPRequestTimeout()
			}
			metrics.SetDHCPRequestQueue(len(s.requestQueue), cap(s.requestQueue))
		}
	}
}

// handleMessage processes a DHCP message and sends a response.
func (s *Server) handleMessage(msg *dhcpv4.DHCPv4, addr net.Addr, conn net.PacketConn, ifaceName string, serverIP net.IP) {
	defer func() {
		if rec := recover(); rec != nil {
			slog.Error("DHCP server: recovered from panic while handling packet",
				"interface", ifaceName, "panic", rec,
				"client", addr.String(), "stack", string(debug.Stack()))
		}
	}()
	msgType := msg.MessageType()

	mac := msg.ClientHWAddr.String()
	clientIP := msg.ClientIPAddr.String()

	// Only a client request is served.
	//
	// RFC 2131 section 3 defines the field rather than mandating a check: every
	// message a client sends to a server carries BOOTREQUEST, and BOOTREPLY
	// travels only the other way. Nothing that legitimately reaches a server
	// port says "I am a reply", so a packet that does is either a forgery or
	// something else's reply that landed on our socket.
	//
	// Answering it would be worse than dropping it, which is what makes this
	// worth a check rather than a shrug: the library derives the reply's opcode
	// from the request's (dhcpv4.WithReply), so anything that is not
	// BOOTREQUEST in comes back out as op=BOOTREQUEST -- a packet no client can
	// accept, and one that reads on the wire as a request.
	if msg.OpCode != dhcpv4.OpcodeBootRequest {
		slog.Warn("DHCP: dropping a message whose opcode is not BOOTREQUEST",
			"opcode", uint8(msg.OpCode), "interface", ifaceName,
			"client", mac, "msg_type", msgType.String())
		return
	}

	// A relayed request is served only for a relay we were told about. The
	// giaddr is the relay's address on the client subnet, so an unexpected one
	// means a device we do not know is forwarding for a network we may have no
	// business handing addresses to -- and it can name any subnet it likes.
	//
	// Silence, not a NAK: the client behind that relay did nothing wrong, and a
	// NAK would tell it to discard a lease that may be perfectly valid on the
	// subnet it actually belongs to.
	if !s.relayIsTrusted(msg) {
		slog.Warn("DHCP: dropping a request from an unlisted relay agent",
			"giaddr", msg.GatewayIPAddr.String(), "interface", ifaceName,
			"client", mac, "msg_type", msgType.String())
		return
	}

	// Option 82 is meaningful only when a relay populated giaddr. A present
	// option on a directly attached request is treated as an untrusted claim;
	// malformed or incomplete relay identity is dropped rather than used for
	// scope or auditing decisions.
	if rawRelayInfo := msg.Options.Get(dhcpv4.OptionRelayAgentInformation); rawRelayInfo != nil {
		if msg.GatewayIPAddr == nil || msg.GatewayIPAddr.IsUnspecified() {
			slog.Warn("DHCP: dropping Option 82 from a directly attached client",
				"interface", ifaceName, "client", mac, "msg_type", msgType.String())
			return
		}
		relayInfo, err := parseRelayAgentInfo(rawRelayInfo)
		if err != nil {
			slog.Warn("DHCP: dropping malformed relay agent information",
				"giaddr", msg.GatewayIPAddr.String(), "interface", ifaceName,
				"client", mac, "msg_type", msgType.String(), "error", err)
			return
		}
		slog.Debug("DHCP: accepted relay agent information",
			"giaddr", msg.GatewayIPAddr.String(),
			"circuit_id", relayAgentInfoLogValue(relayInfo.CircuitID),
			"remote_id", relayAgentInfoLogValue(relayInfo.RemoteID),
			"unknown_suboptions", relayInfo.UnknownSubopts,
			"interface", ifaceName, "client", mac)
	}

	switch msgType {
	case dhcpv4.MessageTypeDiscover:
		resp, err := s.HandleDiscover(msg, ifaceName, serverIP)
		if err != nil {
			slog.Error("DHCP: HandleDiscover error", "mac", mac, "error", err)
			return
		}
		s.sendResponse(resp, msg, addr, conn, ifaceName, serverIP)

	case dhcpv4.MessageTypeRequest:
		resp, err := s.HandleRequest(msg, ifaceName, serverIP)
		if err != nil {
			// An internal failure is not the client's fault. Answering with a
			// NAK would make every client discard a lease that still works —
			// turning a control-plane problem into a network outage. Protocol
			// rejections are already returned as a NAK by HandleRequest, so
			// stay silent here and let the client retry.
			slog.Error("DHCP: HandleRequest error, staying silent", "mac", mac, "error", err)
			return
		}
		if resp == nil {
			// Deliberately no reply: the message was addressed to another
			// server, or the state requires silence (RFC 2131 §4.3.2).
			return
		}
		s.sendResponseBounded(resp, msg, addr, conn, ifaceName, serverIP, s.takeAckDeadline(msg))

	case dhcpv4.MessageTypeRelease:
		if err := s.HandleRelease(msg); err != nil {
			slog.Error("DHCP: HandleRelease error", "mac", mac, "error", err)
		}

	case dhcpv4.MessageTypeDecline:
		if err := s.HandleDecline(msg); err != nil {
			slog.Error("DHCP: HandleDecline error", "mac", mac, "error", err)
		}

	case dhcpv4.MessageTypeInform:
		resp, err := s.HandleInform(msg, ifaceName, serverIP)
		if err != nil {
			slog.Error("DHCP: HandleInform error", "mac", mac, "error", err)
			return
		}
		s.sendResponse(resp, msg, addr, conn, ifaceName, serverIP)
	}

	// Log the event after processing (scope is determined within each handler).
	if s.eventLogger != nil {
		_ = s.eventLogger.LogDHCPEvent(dhcpinternal.DHCPEventType(msgType.String()), "", mac, clientIP, "")
	}
}

// sendResponse sends a DHCP response packet.
func (s *Server) sendResponse(resp *dhcpv4.DHCPv4, req *dhcpv4.DHCPv4, addr net.Addr, conn net.PacketConn, ifaceName string, serverIP net.IP) {
	s.sendResponseBounded(resp, req, addr, conn, ifaceName, serverIP, time.Time{})
}

// sendResponseBounded sends a response unless its send bound has passed. A
// zero deadline means unbounded, which is the behaviour for responses that
// carry no commitment (OFFER, NAK, INFORM).
//
// Dropping a late ACK is not a failure: the commitment behind it stays
// committed, so the address is not handed to anybody else while the original
// client still believes it owns it. The client retries and gets a fresh
// promise.
func (s *Server) sendResponseBounded(resp *dhcpv4.DHCPv4, req *dhcpv4.DHCPv4, addr net.Addr, conn net.PacketConn, ifaceName string, serverIP net.IP, deadline time.Time) {
	if resp == nil {
		return
	}
	if !deadline.IsZero() && time.Now().UTC().After(deadline) {
		slog.Warn("DHCP: withholding a late ACK; the send bound has passed",
			"mac", req.ClientHWAddr.String(), "deadline", deadline.Format(time.RFC3339Nano))
		return
	}
	// Determine destination.
	var dest net.Addr
	if req.GatewayIPAddr != nil && !req.GatewayIPAddr.IsUnspecified() {
		// Relay agent: send to relay agent with port 67.
		dest = &net.UDPAddr{IP: req.GatewayIPAddr, Port: 67}
	} else if !req.ClientIPAddr.IsUnspecified() {
		// Client already has an IP: unicast to it.
		dest = &net.UDPAddr{IP: req.ClientIPAddr, Port: 68}
	} else {
		// Broadcast to client.
		dest = &net.UDPAddr{IP: net.IPv4bcast, Port: 68}
	}

	// A permit taken when the reply was built may have been revoked since:
	// fencing starts while a handler is already holding permission, so the
	// check that matters is here, at the socket, not at acquisition. A revoked
	// permit drains instead of emitting a packet from a node that has lost
	// authority.
	// A nil gate keeps the previous behaviour. A gate that refuses to grant a
	// permit is NOT the same as no gate: a fenced node has lost authority and
	// must stay silent, so a refusal withholds the reply.
	permit, permitErr := s.takePermit()
	if permitErr != nil {
		slog.Warn("DHCP: withholding response; no send permit",
			"dest", dest, "message_type", resp.MessageType().String(), "error", permitErr)
		return
	}
	if permit != nil {
		defer permit.Release()
		if permit.Revoked() {
			slog.Warn("DHCP: withholding response; the send permit was revoked",
				"dest", dest, "message_type", resp.MessageType().String())
			return
		}
	}

	// Last-line ownership recheck: the lease may have been committed while
	// this node still held write authority, but that authority can be
	// revoked before the packet reaches the wire. Fail closed with silence.
	if guard := s.sendAuthorization(); guard != nil {
		if err := guard(); err != nil {
			slog.Warn("DHCP: withholding response; send authorization was revoked",
				"error", err, "dest", dest, "message_type", resp.MessageType().String())
			return
		}
	}

	data := resp.ToBytes()
	if err := writeResponse(conn, data, dest, ifaceName, serverIP); err != nil {
		slog.Error("DHCP server: failed to send response", "dest", dest,
			"interface", ifaceName, "source", serverIP, "error", err)
	}
}

// buildNAK builds a DHCP NAK response.
func (s *Server) buildNAK(req *dhcpv4.DHCPv4, serverIP net.IP, message string) (*dhcpv4.DHCPv4, error) {
	resp, err := dhcpv4.NewReplyFromRequest(req,
		dhcpv4.WithMessageType(dhcpv4.MessageTypeNak),
		dhcpv4.WithServerIP(serverIP),
	)
	if err != nil {
		return nil, err
	}

	if message != "" && s.eventLogger != nil {
		_ = s.eventLogger.LogDHCPEvent(dhcpinternal.EventNak, "", req.ClientHWAddr.String(), "", message)
	}

	return resp, nil
}

// leaseExpiryLoop periodically expires old leases.
func (s *Server) leaseExpiryLoop() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			s.sweepExpiredLeases("periodic")
		case <-s.quit:
			return
		}
	}
}

// sweepExpiredLeases expires lapsed leases and queues the DNS teardown for every
// confirmed binding among them.
//
// The teardown is queued rather than performed here so it is retried on
// failure and survives a restart, exactly like the updates driven by REQUEST.
// Only confirmed bindings are queued: an expired offer or quarantine never
// published a name, so it owns no record to withdraw.
//
// DNSUpdates is intentionally not re-checked here. It controls whether DHCP
// creates or re-publishes a name; expiry cleanup revokes a historical
// DHCP-owned record and is an idempotent delete. Re-reading the flag would
// leave stale ownership behind when a scope disables updates after publishing.
func (s *Server) sweepExpiredLeases(reason string) {
	swept, err := s.ExpireLeasesFromDataPlane()
	if err != nil {
		slog.Error("DHCP server: failed to expire leases", "reason", reason, "error", err)
		return
	}
	for _, l := range swept {
		// Every swept lease stopped being held, whether or not it ever had a
		// name. The observation is what takes the address out of the "in use"
		// column of the IPAM view; the DNS teardown below only applies to
		// confirmed bindings, which are the ones that published one.
		s.observeLease(LeaseObservedExpire, l)

		// The sweep returned the rows as they were before it updated them, so
		// the new status is applied here rather than read back. Hundreds of
		// re-reads per tick would be a second pass over the same table for no
		// new information.
		expired := *l
		expired.Status = lease.LeaseStatusExpired
		s.replicateLeaseState(&expired)

	}
	_ = reason
}

// SetReleaseFactsMutation enables the explicit RELEASE facts seam. Passing nil
// disables it. No default constructor calls this method.
func (s *Server) SetReleaseFactsMutation(cfg *ReleaseFactsMutationConfig) {
	s.releaseFacts = cfg
}

// SetLeaseFactsMutation enables durable facts for mutations with a valid local
// IPAM space mapping. Missing mappings keep DHCP service available and are
// reported; control database reads are not permitted on the request path.
func (s *Server) SetLeaseFactsMutation(cfg *LeaseFactsMutationConfig) {
	s.leaseFacts = cfg
}

// SetRequestAdmission configures the bounded request queue and worker count.
// It must be called before Start; non-positive values restore safe defaults.
func (s *Server) SetRequestAdmission(queueCapacity, workers int) {
	if queueCapacity <= 0 {
		queueCapacity = defaultRequestQueueCapacity
	}
	if workers <= 0 {
		workers = defaultRequestWorkers
	}
	s.admissionMu.Lock()
	defer s.admissionMu.Unlock()
	if s.started {
		return
	}
	s.requestQueue = make(chan dhcpRequest, queueCapacity)
	s.workers = workers
}

// isStopped checks if the server has been stopped.
func (s *Server) isStopped() bool {
	select {
	case <-s.quit:
		return true
	default:
		return false
	}
}

var ErrShutdownTimeout = errors.New("dhcp server: shutdown timed out")

// Shutdown gracefully stops the DHCP server. A timeout or cancelled context is
// returned to the caller instead of being reported as a successful drain.
// Already-durable WAL events remain in the WAL; staged projection owners must
// replay them on the next startup when their applier did not drain.
func (s *Server) Shutdown(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	slog.Info("DHCP server: shutting down...")
	s.admissionMu.Lock()
	defer s.admissionMu.Unlock()
	s.shutdownOnce.Do(func() {
		close(s.quit)
		for _, conn := range s.listeners {
			_ = conn.Close()
		}
	})

	// Wait for receive loops and workers with both a bounded fallback and the
	// caller's cancellation. Neither path is a successful drain.
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		s.workerWG.Wait()
		close(done)
	}()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case <-done:
		slog.Info("DHCP server: receive loops exited cleanly")
		return nil
	case <-timer.C:
		slog.Warn("DHCP server: shutdown timed out waiting for receive loops")
		return ErrShutdownTimeout
	case <-ctx.Done():
		slog.Warn("DHCP server: shutdown context cancelled")
		return ctx.Err()
	}
}
