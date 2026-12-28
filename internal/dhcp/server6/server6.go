// Package server6 answers DHCPv6 messages.
//
// Scope is deliberately narrow (ADR-0015): Solicit/Advertise, Request/Reply,
// Renew and Rebind/Reply, Release/Decline/Reply, and stateless
// Information-request/Reply. Relay-forward is unwrapped and relay-reply is
// wrapped. Nothing here implements Rapid Commit, Reconfigure, DHCPv6 HA, or
// DDNS AAAA -- each of those is a separate R3 gate and claiming them from this
// package would be a lie.
//
// RFC 9915 obsoletes IA_TA and the Server Unicast option together with the
// UseMulticast status code. The pinned dhcpv6 library still ships them, so this
// package never emits any of the three.
//
// DHCPv6 never configures a default gateway. A client learns its default route
// from Router Advertisements, which is a different protocol with a different
// trust model; putting a route in a DHCPv6 reply would be pretending to be a
// router.
package server6

import (
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv6"
	"github.com/insomniacslk/dhcp/iana"
	"github.com/jincaiw/GoDDI/internal/dhcp/timeopt"
	"github.com/jincaiw/GoDDI/internal/dhcp/v6ingress"
	"net/netip"
	"sync/atomic"
)

// Errors returned by the handler.
var (
	// ErrNotForUs means the message is addressed to a different server.
	ErrNotForUs = errors.New("dhcpv6 message is not addressed to this server")
	// ErrNoClientID means a message that must carry a client identifier does not.
	ErrNoClientID = errors.New("dhcpv6 message has no client identifier")
	// ErrUnsupportedMessage means the message type is outside this scope.
	ErrUnsupportedMessage = errors.New("dhcpv6 message type is not handled")
	// ErrNoPool means no pool can serve the requested identity.
	ErrNoPool = errors.New("no pool serves this request")
)

// Binding is one committed DHCPv6 promise: an IA_NA address or an IA_PD prefix.
type Binding struct {
	Address   net.IP
	PrefixLen int
	DUID      []byte
	IAID      [4]byte
	Kind      string // "na" or "pd"
	Preferred time.Duration
	Valid     time.Duration
}

// Store is the persistence the handler needs. Keeping it an interface means the
// message logic can be tested without a database, and it is also the seam where
// the hold model will attach once a committing Reply writes one atomically.
type Store interface {
	// NextAddress returns a free IA_NA address for the client, or nil when the
	// pool has none.
	NextAddress(duid []byte, iaid [4]byte, hint net.IP) (net.IP, error)
	// NextPrefix returns a free IA_PD prefix for the client, or nil.
	NextPrefix(duid []byte, iaid [4]byte, hint *net.IPNet) (*net.IPNet, error)
	// Commit records the binding. It must be durable before the reply is sent.
	Commit(b Binding) error
	// Lookup returns the binding this client already holds for the IA, or nil.
	Lookup(duid []byte, iaid [4]byte, kind string) (*Binding, error)
	// Held returns a binding the client may be offered again. Unlike Lookup it
	// also checks that the resource still belongs to an enabled pool: a binding
	// for an address the operator has since withdrawn must not be re-offered.
	Held(duid []byte, iaid [4]byte, kind string) (*Binding, error)
	// Release gives the binding back.
	Release(duid []byte, iaid [4]byte, kind string) error
	// Decline quarantines the binding after the client reported the address in
	// use. It is not a release: the address must not be offered again until the
	// quarantine ends.
	Decline(duid []byte, iaid [4]byte, kind string) error
	// ExpireBindings moves bindings past their valid lifetime out of the held
	// set and reports how many moved, so an address whose lease ran out can be
	// offered again.
	ExpireBindings() (int, error)
	// Scoped returns a view restricted to one pool. Scope selection is an
	// ingress decision, not something a client-supplied option may influence.
	Scoped(poolID string) Store
}

// Lifetimes carries the two v6 lease timers a reply must state.
type Lifetimes struct {
	Preferred time.Duration
	Valid     time.Duration
	// T1/T2 are the renewal/rebinding timers on the wire. They derive from
	// the valid lifetime, not from the preferred one: the client renews
	// against the lease it actually holds.
	T1 time.Duration
	T2 time.Duration
}

// DefaultLifetimes derives the v6 timers from a valid lifetime: preferred is
// floor(valid*0.8), which can never exceed valid.
func NewLifetimes(valid time.Duration) (Lifetimes, error) {
	tm := timeopt.DefaultsFor(valid)
	if err := timeopt.Validate(tm); err != nil {
		return Lifetimes{}, err
	}
	return Lifetimes{
		Preferred: valid * 8 / 10,
		Valid:     valid,
		T1:        tm.T1,
		T2:        tm.T2,
	}, nil
}

// DefaultLifetimes returns the contract's 3600/1800/3150 default. An error is
// impossible for the constant default, so a failure is a programming error.
func DefaultLifetimes() Lifetimes {
	tm, err := NewLifetimes(timeopt.DefaultLease)
	if err != nil {
		panic(err)
	}
	return tm
}

// ServerID is the DUID this server presents. It is stable for the life of the
// process and is the only identity a client can use to tell servers apart.
type ServerID struct {
	DUID dhcpv6.DUID
}

// NewServerID builds a DUID-LL from a hardware address.
func NewServerID(hw net.HardwareAddr) (ServerID, error) {
	duid := &dhcpv6.DUIDLL{HWType: iana.HWTypeEthernet, LinkLayerAddr: hw}
	raw := duid.ToBytes()
	parsed, err := dhcpv6.DUIDFromBytes(raw)
	if err != nil {
		return ServerID{}, fmt.Errorf("parse server DUID: %w", err)
	}
	return ServerID{DUID: parsed}, nil
}

// Server answers DHCPv6 messages against a Store.
type Server struct {
	ID        ServerID
	Store     Store
	Lifetimes Lifetimes
	// DNS is the recursive resolver list sent to clients that ask for it. It is
	// configuration, not an allocation, so it never affects a lease.
	DNS []net.IP
	// Ingress maps externally verified socket/relay facts to one pool. When
	// nil, the server serves every configured pool (used only by legacy tests).
	Ingress *v6ingress.Table
	// Listening is shared by the socket owner and the local status probe.
	Listening *atomic.Bool
}

// Handle answers one DHCPv6 message.
//
// A relay-forward is unwrapped first: the inner message is answered, then the
// answer is wrapped in a relay-reply carrying the same link and peer addresses,
// because that is the only path back to a client behind a relay. Everything
// else is answered directly.
//
// A message this server does not answer returns (nil, nil): silence is the
// correct answer to a message addressed elsewhere, and inventing an error reply
// would let an off-path attacker use the server to reflect traffic.
func (s *Server) Handle(raw dhcpv6.DHCPv6) (dhcpv6.DHCPv6, error) {
	return s.HandleFrom(raw, "", net.IP{}, net.IP{})
}

// HandleFrom is the real ingress path: the interface and source come from the
// socket, and the link address comes from a verified relay header. None of them
// may be supplied by the client.
func (s *Server) HandleFrom(raw dhcpv6.DHCPv6, iface string, link net.IP, source net.IP) (dhcpv6.DHCPv6, error) {
	relay, inner := unwrap(raw)
	if inner == nil {
		return nil, ErrUnsupportedMessage
	}

	server := s
	if s.Ingress != nil {
		linkAddr := v6ingress.Addr(link)
		if !linkAddr.IsValid() && relay != nil {
			linkAddr = v6ingress.Addr(relay.LinkAddr)
		}
		if !linkAddr.IsValid() {
			linkAddr = netip.IPv6Unspecified()
		}
		poolID, err := s.Ingress.Match(v6ingress.Packet{
			Interface: iface, LinkAddress: linkAddr, Source: v6ingress.Addr(source),
		})
		if err != nil {
			// Ambiguous, untrusted or unknown ingress is silence, never a
			// default pool and never an error reply a client can learn from.
			return nil, nil
		}
		copyOf := *s
		copyOf.Store = s.Store.Scoped(poolID)
		server = &copyOf
	}

	reply, err := server.answer(inner)
	if err != nil {
		if errors.Is(err, ErrNotForUs) {
			return nil, nil
		}
		return nil, err
	}
	if reply == nil {
		return nil, nil
	}
	if relay == nil {
		return reply, nil
	}
	wrapped, err := dhcpv6.NewRelayReplFromRelayForw(relay, reply.(*dhcpv6.Message))
	if err != nil {
		return nil, fmt.Errorf("wrap relay-reply: %w", err)
	}
	return wrapped, nil
}

// unwrap returns the innermost relay (nil when the message was not relayed) and
// the client message inside it.
func unwrap(raw dhcpv6.DHCPv6) (*dhcpv6.RelayMessage, *dhcpv6.Message) {
	switch m := raw.(type) {
	case *dhcpv6.Message:
		return nil, m
	case *dhcpv6.RelayMessage:
		inner, err := dhcpv6.DecapsulateRelay(m)
		if err != nil {
			return nil, nil
		}
		if nested, ok := inner.(*dhcpv6.RelayMessage); ok {
			relay, msg := unwrap(nested)
			// The outermost relay is the one the reply must go back through.
			return relay, msg
		}
		msg, ok := inner.(*dhcpv6.Message)
		if !ok {
			return nil, nil
		}
		return m, msg
	default:
		return nil, nil
	}
}

// answer produces the reply for a non-relayed message.
func (s *Server) answer(msg *dhcpv6.Message) (dhcpv6.DHCPv6, error) {
	// A message naming a different server is that server's business. Answering
	// it would let two servers fight over one client.
	if sid := msg.Options.ServerID(); sid != nil && !duidEqual(sid, s.ID.DUID) {
		return nil, ErrNotForUs
	}

	clientID := msg.Options.ClientID()
	if clientID == nil {
		return nil, ErrNoClientID
	}

	switch msg.MessageType {
	case dhcpv6.MessageTypeSolicit:
		return s.advertise(msg, clientID)
	case dhcpv6.MessageTypeRequest, dhcpv6.MessageTypeRenew, dhcpv6.MessageTypeRebind:
		return s.replyWithLeases(msg, clientID)
	case dhcpv6.MessageTypeRelease:
		return s.release(msg, clientID)
	case dhcpv6.MessageTypeDecline:
		return s.decline(msg, clientID)
	case dhcpv6.MessageTypeInformationRequest:
		return s.informationReply(msg, clientID)
	default:
		return nil, ErrUnsupportedMessage
	}
}

// advertise answers a SOLICIT with an ADVERTISE.
//
// An ADVERTISE is not a promise: nothing is committed here. The commitment is
// made when the client sends the matching REQUEST, and that is where a binding
// has to be durable before the reply leaves.
func (s *Server) advertise(msg *dhcpv6.Message, clientID dhcpv6.DUID) (dhcpv6.DHCPv6, error) {
	adv, err := dhcpv6.NewAdvertiseFromSolicit(msg)
	if err != nil {
		return nil, fmt.Errorf("build advertise: %w", err)
	}
	if err := s.attachIAs(adv, msg, clientID, false); err != nil {
		return nil, err
	}
	adv.AddOption(dhcpv6.OptServerID(s.ID.DUID))
	s.attachStateless(adv, msg)
	return adv, nil
}

// replyWithLeases answers REQUEST/RENEW/REBIND and commits what it promises.
func (s *Server) replyWithLeases(msg *dhcpv6.Message, clientID dhcpv6.DUID) (dhcpv6.DHCPv6, error) {
	reply, err := dhcpv6.NewReplyFromMessage(msg)
	if err != nil {
		return nil, fmt.Errorf("build reply: %w", err)
	}
	if err := s.attachIAs(reply, msg, clientID, true); err != nil {
		return nil, err
	}
	reply.AddOption(dhcpv6.OptServerID(s.ID.DUID))
	s.attachStateless(reply, msg)
	return reply, nil
}

// release answers RELEASE and DECLINE. The reply carries no lease: the client is
// telling the server it no longer wants one.
func (s *Server) release(msg *dhcpv6.Message, clientID dhcpv6.DUID) (dhcpv6.DHCPv6, error) {
	duid := clientID.ToBytes()
	for _, ia := range msg.Options.IANA() {
		if err := s.Store.Release(duid, ia.IaId, "na"); err != nil {
			return nil, fmt.Errorf("release IA_NA: %w", err)
		}
	}
	for _, ia := range msg.Options.IAPD() {
		if err := s.Store.Release(duid, ia.IaId, "pd"); err != nil {
			return nil, fmt.Errorf("release IA_PD: %w", err)
		}
	}
	reply, err := dhcpv6.NewReplyFromMessage(msg)
	if err != nil {
		return nil, fmt.Errorf("build release reply: %w", err)
	}
	reply.AddOption(dhcpv6.OptServerID(s.ID.DUID))
	return reply, nil
}

// decline answers DECLINE, which is not a release.
//
// A DECLINE says the client found the address already in use. Treating it as a
// release freed the address immediately, so the next solicit was offered the same
// address again -- the decline loop the v4 path fixed with a quarantine. The
// binding is marked conflict instead, and a conflict binding is not a candidate
// (bindingRanges only takes active and offered), so the address leaves the pool
// for as long as the quarantine holds.
func (s *Server) decline(msg *dhcpv6.Message, clientID dhcpv6.DUID) (dhcpv6.DHCPv6, error) {
	duid := clientID.ToBytes()
	for _, ia := range msg.Options.IANA() {
		if err := s.Store.Decline(duid, ia.IaId, "na"); err != nil {
			return nil, fmt.Errorf("decline IA_NA: %w", err)
		}
	}
	for _, ia := range msg.Options.IAPD() {
		if err := s.Store.Decline(duid, ia.IaId, "pd"); err != nil {
			return nil, fmt.Errorf("decline IA_PD: %w", err)
		}
	}
	reply, err := dhcpv6.NewReplyFromMessage(msg)
	if err != nil {
		return nil, fmt.Errorf("build decline reply: %w", err)
	}
	reply.AddOption(dhcpv6.OptServerID(s.ID.DUID))
	return reply, nil
}

// ExpireBindings runs the store's expiry sweep.
//
// Nothing swept v6 bindings on its own, so an address stayed out of the candidate
// pool for ever once its valid lifetime had passed: the pool leaked one address
// per lease. The v4 server has leaseExpiryLoop for this; the caller drives the
// same cadence here.
func (s *Server) ExpireBindings() (int, error) {
	if s.Store == nil {
		return 0, nil
	}
	return s.Store.ExpireBindings()
}

// informationReply answers a stateless INFORMATION-REQUEST.
//
// It must carry no lease and no lifetimes: the client asked for configuration
// only, and answering with an address would create a binding nobody requested.
func (s *Server) informationReply(msg *dhcpv6.Message, _ dhcpv6.DUID) (dhcpv6.DHCPv6, error) {
	reply, err := dhcpv6.NewReplyFromMessage(msg)
	if err != nil {
		return nil, fmt.Errorf("build information reply: %w", err)
	}
	reply.AddOption(dhcpv6.OptServerID(s.ID.DUID))
	s.attachStateless(reply, msg)
	return reply, nil
}

// attachIAs puts an IA_NA and/or IA_PD into the reply for every IA the client
// asked about.
//
// commit decides whether the answer is a promise. An ADVERTISE passes false:
// nothing is written, because the client has not accepted anything yet.
func (s *Server) attachIAs(out *dhcpv6.Message, msg *dhcpv6.Message, clientID dhcpv6.DUID, commit bool) error {
	duid := clientID.ToBytes()

	for _, ia := range msg.Options.IANA() {
		addr, err := s.addressFor(duid, ia.IaId, ia)
		if err != nil {
			return err
		}
		if addr == nil {
			// NoAddrsAvail is the honest answer: the client should try another
			// server rather than wait for an address that will not come.
			out.AddOption(&dhcpv6.OptIANA{
				IaId: ia.IaId,
				Options: dhcpv6.IdentityOptions{Options: []dhcpv6.Option{
					&dhcpv6.OptStatusCode{StatusCode: iana.StatusNoAddrsAvail},
				}},
			})
			continue
		}
		if commit {
			if err := s.Store.Commit(Binding{
				Address: addr, PrefixLen: 128, DUID: duid, IAID: ia.IaId, Kind: "na",
				Preferred: s.Lifetimes.Preferred, Valid: s.Lifetimes.Valid,
			}); err != nil {
				return fmt.Errorf("commit IA_NA: %w", err)
			}
		}
		out.AddOption(&dhcpv6.OptIANA{
			IaId: ia.IaId,
			T1:   s.Lifetimes.T1,
			T2:   s.Lifetimes.T2,
			Options: dhcpv6.IdentityOptions{Options: []dhcpv6.Option{
				&dhcpv6.OptIAAddress{
					IPv6Addr:          addr,
					PreferredLifetime: s.Lifetimes.Preferred,
					ValidLifetime:     s.Lifetimes.Valid,
				},
			}},
		})
	}

	for _, ia := range msg.Options.IAPD() {
		prefix, err := s.prefixFor(duid, ia.IaId, ia)
		if err != nil {
			return err
		}
		if prefix == nil {
			out.AddOption(&dhcpv6.OptIAPD{
				IaId: ia.IaId,
				Options: dhcpv6.PDOptions{Options: []dhcpv6.Option{
					&dhcpv6.OptStatusCode{StatusCode: iana.StatusNoPrefixAvail},
				}},
			})
			continue
		}
		if commit {
			if err := s.Store.Commit(Binding{
				Address: prefix.IP, PrefixLen: prefixOnes(prefix), DUID: duid, IAID: ia.IaId, Kind: "pd",
				Preferred: s.Lifetimes.Preferred, Valid: s.Lifetimes.Valid,
			}); err != nil {
				return fmt.Errorf("commit IA_PD: %w", err)
			}
		}
		out.AddOption(&dhcpv6.OptIAPD{
			IaId: ia.IaId,
			T1:   s.Lifetimes.T1,
			T2:   s.Lifetimes.T2,
			Options: dhcpv6.PDOptions{Options: []dhcpv6.Option{
				&dhcpv6.OptIAPrefix{
					PreferredLifetime: s.Lifetimes.Preferred,
					ValidLifetime:     s.Lifetimes.Valid,
					Prefix:            prefix,
				},
			}},
		})
	}
	return nil
}

// addressFor returns the address to offer, preferring what the client already
// holds so a renew does not move it to a different address.
func (s *Server) addressFor(duid []byte, iaid [4]byte, ia *dhcpv6.OptIANA) (net.IP, error) {
	if held, err := s.Store.Held(duid, iaid, "na"); err != nil {
		return nil, err
	} else if held != nil && held.Address != nil {
		return held.Address, nil
	}
	var hint net.IP
	for _, opt := range ia.Options.Options {
		if addr, ok := opt.(*dhcpv6.OptIAAddress); ok && addr.IPv6Addr != nil {
			hint = addr.IPv6Addr
			break
		}
	}
	return s.Store.NextAddress(duid, iaid, hint)
}

// prefixFor returns the prefix to offer, preferring the one already held.
func (s *Server) prefixFor(duid []byte, iaid [4]byte, ia *dhcpv6.OptIAPD) (*net.IPNet, error) {
	if held, err := s.Store.Held(duid, iaid, "pd"); err != nil {
		return nil, err
	} else if held != nil && held.Address != nil {
		return &net.IPNet{IP: held.Address, Mask: net.CIDRMask(held.PrefixLen, 128)}, nil
	}
	var hint *net.IPNet
	for _, opt := range ia.Options.Options {
		if p, ok := opt.(*dhcpv6.OptIAPrefix); ok && p.Prefix != nil {
			hint = p.Prefix
			break
		}
	}
	return s.Store.NextPrefix(duid, iaid, hint)
}

// attachStateless adds the configuration options a client asked for. Only the
// options in the client's request list are sent, so the reply carries nothing
// the client did not ask about.
func (s *Server) attachStateless(out *dhcpv6.Message, msg *dhcpv6.Message) {
	oro := msg.Options.RequestedOptions()
	for _, code := range oro {
		switch code {
		case dhcpv6.OptionDNSRecursiveNameServer:
			if len(s.DNS) > 0 {
				out.AddOption(dhcpv6.OptDNS(s.DNS...))
			}
		}
	}
}

// prefixOnes returns the prefix length of an IPNet.
func prefixOnes(n *net.IPNet) int {
	ones, _ := n.Mask.Size()
	return ones
}

// duidEqual reports whether two DUIDs are the same bytes.
func duidEqual(a, b dhcpv6.DUID) bool {
	ab := a.ToBytes()
	bb := b.ToBytes()
	if len(ab) != len(bb) {
		return false
	}
	for i := range ab {
		if ab[i] != bb[i] {
			return false
		}
	}
	return true
}
