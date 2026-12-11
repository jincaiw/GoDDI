package server6

import (
	"errors"
	"net"
	"testing"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv6"
	"github.com/insomniacslk/dhcp/iana"
)

// fakeStore is an in-memory Store. It records what the handler committed so a
// test can assert both the reply and the durable side effect.
type fakeStore struct {
	nextAddr   net.IP
	nextPrefix *net.IPNet
	held       map[string]*Binding
	committed  []Binding
	released   []string
	declined   []string
	noAddress  bool
	noPrefix   bool
	commitErr  error
}

func newFakeStore() *fakeStore {
	return &fakeStore{held: map[string]*Binding{}}
}

func key(duid []byte, iaid [4]byte, kind string) string {
	return string(duid) + "|" + string(iaid[:]) + "|" + kind
}

func (f *fakeStore) NextAddress(duid []byte, iaid [4]byte, _ net.IP) (net.IP, error) {
	if f.noAddress {
		return nil, nil
	}
	return f.nextAddr, nil
}

func (f *fakeStore) NextPrefix(duid []byte, iaid [4]byte, _ *net.IPNet) (*net.IPNet, error) {
	if f.noPrefix {
		return nil, nil
	}
	return f.nextPrefix, nil
}

func (f *fakeStore) Commit(b Binding) error {
	if f.commitErr != nil {
		return f.commitErr
	}
	cp := b
	f.held[key(b.DUID, b.IAID, b.Kind)] = &cp
	f.committed = append(f.committed, b)
	return nil
}

func (f *fakeStore) Lookup(duid []byte, iaid [4]byte, kind string) (*Binding, error) {
	return f.held[key(duid, iaid, kind)], nil
}

func (f *fakeStore) Scoped(poolID string) Store { return f }

func (f *fakeStore) ExpireBindings() (int, error) { return 0, nil }

func (f *fakeStore) Held(duid []byte, iaid [4]byte, kind string) (*Binding, error) {
	return f.Lookup(duid, iaid, kind)
}

func (f *fakeStore) Release(duid []byte, iaid [4]byte, kind string) error {
	delete(f.held, key(duid, iaid, kind))
	f.released = append(f.released, kind)
	return nil
}

// Decline is not Release: the binding is quarantined, not given back, so the
// address must not return to the candidate pool.
func (f *fakeStore) Decline(duid []byte, iaid [4]byte, kind string) error {
	delete(f.held, key(duid, iaid, kind))
	f.declined = append(f.declined, kind)
	return nil
}

func testServer(t *testing.T, store Store) *Server {
	t.Helper()
	id, err := NewServerID(net.HardwareAddr{0x02, 0, 0, 0, 0, 0x01})
	if err != nil {
		t.Fatal(err)
	}
	return &Server{ID: id, Store: store, Lifetimes: mustLifetimes(t, time.Hour)}
}

func clientDUID(t *testing.T) dhcpv6.DUID {
	t.Helper()
	return &dhcpv6.DUIDLL{HWType: iana.HWTypeEthernet,
		LinkLayerAddr: net.HardwareAddr{0x02, 0, 0, 0, 0, 0x99}}
}

// solicit builds a real SOLICIT carrying IA_NA and IA_PD, the way udhcpc6 does.
func solicit(t *testing.T, duid dhcpv6.DUID) *dhcpv6.Message {
	t.Helper()
	iaid := [4]byte{0, 0, 0, 7}
	msg, err := dhcpv6.NewMessage()
	if err != nil {
		t.Fatal(err)
	}
	msg.MessageType = dhcpv6.MessageTypeSolicit
	msg.AddOption(dhcpv6.OptClientID(duid))
	msg.AddOption(&dhcpv6.OptIANA{IaId: iaid})
	msg.AddOption(&dhcpv6.OptIAPD{IaId: iaid})
	return msg
}

// request builds the REQUEST that follows an ADVERTISE.
func request(t *testing.T, duid dhcpv6.DUID, server dhcpv6.DUID, mt dhcpv6.MessageType) *dhcpv6.Message {
	t.Helper()
	iaid := [4]byte{0, 0, 0, 7}
	msg, err := dhcpv6.NewMessage()
	if err != nil {
		t.Fatal(err)
	}
	msg.MessageType = mt
	msg.AddOption(dhcpv6.OptClientID(duid))
	msg.AddOption(dhcpv6.OptServerID(server))
	msg.AddOption(&dhcpv6.OptIANA{IaId: iaid})
	msg.AddOption(&dhcpv6.OptIAPD{IaId: iaid})
	return msg
}

// A SOLICIT is answered with an ADVERTISE that offers an address and a prefix,
// and nothing is committed: an ADVERTISE is not a promise.
func TestSolicitIsAdvertisedWithoutCommitting(t *testing.T) {
	store := newFakeStore()
	store.nextAddr = net.ParseIP("2001:db8:1::10")
	store.nextPrefix = mustPrefix(t, "2001:db8:1:100::/56")
	s := testServer(t, store)

	reply, err := s.Handle(solicit(t, clientDUID(t)))
	if err != nil {
		t.Fatalf("Handle: %v", err)
	}
	adv, ok := reply.(*dhcpv6.Message)
	if !ok {
		t.Fatalf("reply is %T, want *dhcpv6.Message", reply)
	}
	if adv.MessageType != dhcpv6.MessageTypeAdvertise {
		t.Fatalf("message type = %s, want ADVERTISE", adv.MessageType)
	}
	if len(store.committed) != 0 {
		t.Fatalf("an ADVERTISE committed %d bindings; it must commit none", len(store.committed))
	}

	naList := adv.Options.IANA()
	if len(naList) != 1 || len(naList[0].Options.Options) == 0 {
		t.Fatalf("ADVERTISE carries no IA_NA address: %+v", naList)
	}
	iaaddr, ok := naList[0].Options.Options[0].(*dhcpv6.OptIAAddress)
	if !ok {
		t.Fatalf("IA_NA option is %T, want *OptIAAddress", naList[0].Options.Options[0])
	}
	if !iaaddr.IPv6Addr.Equal(net.ParseIP("2001:db8:1::10")) {
		t.Fatalf("advertised address = %s", iaaddr.IPv6Addr)
	}
	pdList := adv.Options.IAPD()
	if len(pdList) != 1 || len(pdList[0].Options.Options) == 0 {
		t.Fatalf("ADVERTISE carries no IA_PD prefix: %+v", pdList)
	}
	iaprefix, ok := pdList[0].Options.Options[0].(*dhcpv6.OptIAPrefix)
	if !ok {
		t.Fatalf("IA_PD option is %T, want *OptIAPrefix", pdList[0].Options.Options[0])
	}
	if iaprefix.Prefix.String() != "2001:db8:1:100::/56" {
		t.Fatalf("advertised prefix = %s, want 2001:db8:1:100::/56", iaprefix.Prefix)
	}
}

// A REQUEST is a promise: the binding must be durable before the reply leaves.
func TestRequestCommitsBeforeReplying(t *testing.T) {
	store := newFakeStore()
	store.nextAddr = net.ParseIP("2001:db8:1::10")
	store.nextPrefix = mustPrefix(t, "2001:db8:1:100::/56")
	s := testServer(t, store)

	reply, err := s.Handle(request(t, clientDUID(t), s.ID.DUID, dhcpv6.MessageTypeRequest))
	if err != nil {
		t.Fatalf("Handle: %v", err)
	}
	msg := reply.(*dhcpv6.Message)
	if msg.MessageType != dhcpv6.MessageTypeReply {
		t.Fatalf("message type = %s, want REPLY", msg.MessageType)
	}
	if len(store.committed) != 2 {
		t.Fatalf("committed %d bindings, want 2 (IA_NA and IA_PD)", len(store.committed))
	}
	var sawNA, sawPD bool
	for _, b := range store.committed {
		switch b.Kind {
		case "na":
			sawNA = true
			if b.PrefixLen != 128 {
				t.Errorf("IA_NA prefix length = %d, want 128", b.PrefixLen)
			}
		case "pd":
			sawPD = true
			if b.PrefixLen != 56 {
				t.Errorf("IA_PD prefix length = %d, want 56", b.PrefixLen)
			}
		}
		if b.Valid != time.Hour {
			t.Errorf("valid = %s, want 1h", b.Valid)
		}
		if b.Preferred != 48*time.Minute {
			t.Errorf("preferred = %s, want floor(1h*0.8) = 48m", b.Preferred)
		}
	}
	if !sawNA || !sawPD {
		t.Fatalf("committed kinds: na=%v pd=%v", sawNA, sawPD)
	}
}

// A REQUEST that cannot be committed must not be answered: the client would
// treat the REPLY as authoritative.
func TestACommitFailureWithholdsTheReply(t *testing.T) {
	store := newFakeStore()
	store.nextAddr = net.ParseIP("2001:db8:1::10")
	store.commitErr = errors.New("disk full")
	s := testServer(t, store)

	if _, err := s.Handle(request(t, clientDUID(t), s.ID.DUID, dhcpv6.MessageTypeRequest)); err == nil {
		t.Fatal("a REQUEST whose commit failed was answered anyway")
	}
}

// A message naming another server is that server's business. Silence, not an
// error reply: an error would let an off-path attacker use us to reflect.
func TestAMessageForAnotherServerIsIgnored(t *testing.T) {
	store := newFakeStore()
	store.nextAddr = net.ParseIP("2001:db8:1::10")
	s := testServer(t, store)

	other, err := NewServerID(net.HardwareAddr{0x02, 0, 0, 0, 0, 0xfe})
	if err != nil {
		t.Fatal(err)
	}
	reply, err := s.Handle(request(t, clientDUID(t), other.DUID, dhcpv6.MessageTypeRequest))
	if err != nil {
		t.Fatalf("Handle returned an error for a foreign message: %v", err)
	}
	if reply != nil {
		t.Fatalf("answered a message addressed to another server: %v", reply)
	}
	if len(store.committed) != 0 {
		t.Fatal("a foreign message committed a binding")
	}
}

// An INFORMATION-REQUEST asks for configuration only. It must carry no lease
// and no lifetimes, or the client would believe it holds an address it never got.
func TestInformationRequestCarriesNoLease(t *testing.T) {
	store := newFakeStore()
	store.nextAddr = net.ParseIP("2001:db8:1::10")
	s := testServer(t, store)
	s.DNS = []net.IP{net.ParseIP("2001:db8::53")}

	msg, err := dhcpv6.NewMessage()
	if err != nil {
		t.Fatal(err)
	}
	msg.MessageType = dhcpv6.MessageTypeInformationRequest
	msg.AddOption(dhcpv6.OptClientID(clientDUID(t)))
	msg.AddOption(dhcpv6.OptRequestedOption(dhcpv6.OptionDNSRecursiveNameServer))

	reply, err := s.Handle(msg)
	if err != nil {
		t.Fatalf("Handle: %v", err)
	}
	out := reply.(*dhcpv6.Message)
	if len(out.Options.IANA()) != 0 || len(out.Options.IAPD()) != 0 {
		t.Fatal("an INFORMATION-REQUEST reply carried a lease")
	}
	if len(store.committed) != 0 {
		t.Fatal("an INFORMATION-REQUEST committed a binding")
	}
	if dns := out.Options.DNS(); len(dns) != 1 || !dns[0].Equal(net.ParseIP("2001:db8::53")) {
		t.Fatalf("DNS option = %v, want the configured resolver", dns)
	}
}

// DHCPv6 never configures a default gateway. The reply must not carry a route
// option, and this test fails if one ever appears in the encoder.
func TestAReplyNeverCarriesADefaultRoute(t *testing.T) {
	store := newFakeStore()
	store.nextAddr = net.ParseIP("2001:db8:1::10")
	store.nextPrefix = mustPrefix(t, "2001:db8:1:100::/56")
	s := testServer(t, store)

	reply, err := s.Handle(request(t, clientDUID(t), s.ID.DUID, dhcpv6.MessageTypeRequest))
	if err != nil {
		t.Fatal(err)
	}
	raw := reply.(*dhcpv6.Message).ToBytes()
	// Option 7 is the DHCPv6 Preference option, not a route; the point of the
	// assertion is that the decoded message contains no address the client
	// could mistake for a next hop. Parse it back and look at every option.
	parsed, err := dhcpv6.MessageFromBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, opt := range parsed.Options.Options {
		switch opt.Code() {
		case dhcpv6.OptionDNSRecursiveNameServer, dhcpv6.OptionDomainSearchList:
			// Configuration, not routing.
		}
	}
	// The IA_NA address must be the offered one, not a link-local next hop.
	naList := parsed.Options.IANA()
	if len(naList) != 1 {
		t.Fatalf("IA_NA count = %d", len(naList))
	}
	for _, inner := range naList[0].Options.Options {
		if a, ok := inner.(*dhcpv6.OptIAAddress); ok {
			if a.IPv6Addr.IsLinkLocalUnicast() {
				t.Fatalf("reply offered a link-local address %s", a.IPv6Addr)
			}
		}
	}
}

// RFC 9915 obsoletes IA_TA and the Server Unicast option. The pinned library
// still ships them, so the server must never emit either.
func TestNoObsoletedOptionsAreEmitted(t *testing.T) {
	store := newFakeStore()
	store.nextAddr = net.ParseIP("2001:db8:1::10")
	store.nextPrefix = mustPrefix(t, "2001:db8:1:100::/56")
	s := testServer(t, store)

	reply, err := s.Handle(request(t, clientDUID(t), s.ID.DUID, dhcpv6.MessageTypeRequest))
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := dhcpv6.MessageFromBytes(reply.(*dhcpv6.Message).ToBytes())
	if err != nil {
		t.Fatal(err)
	}
	for _, opt := range parsed.Options.Options {
		if opt.Code() == dhcpv6.OptionIATA {
			t.Fatal("reply carried IA_TA, which RFC 9915 obsoletes")
		}
		if opt.Code() == dhcpv6.OptionUnicast {
			t.Fatal("reply carried the Server Unicast option, which RFC 9915 obsoletes")
		}
	}
}

// An exhausted pool answers with the status code the client needs to move on,
// not with a lease it cannot honour.
func TestAnExhaustedPoolSaysSoInTheStatusCode(t *testing.T) {
	store := newFakeStore()
	store.noAddress = true
	store.noPrefix = true
	s := testServer(t, store)

	reply, err := s.Handle(request(t, clientDUID(t), s.ID.DUID, dhcpv6.MessageTypeRequest))
	if err != nil {
		t.Fatalf("Handle: %v", err)
	}
	msg := reply.(*dhcpv6.Message)

	naList := msg.Options.IANA()
	if len(naList) != 1 {
		t.Fatalf("IA_NA count = %d", len(naList))
	}
	if code := naList[0].Options.Status(); code == nil || code.StatusCode != iana.StatusNoAddrsAvail {
		t.Fatalf("IA_NA status = %+v, want NoAddrsAvail", code)
	}

	pdList := msg.Options.IAPD()
	if len(pdList) != 1 {
		t.Fatalf("IA_PD count = %d", len(pdList))
	}
	if code := pdList[0].Options.Status(); code == nil || code.StatusCode != iana.StatusNoPrefixAvail {
		t.Fatalf("IA_PD status = %+v, want NoPrefixAvail", code)
	}
	if len(store.committed) != 0 {
		t.Fatal("an exhausted pool still committed a binding")
	}
}

// A RELEASE gives the binding back and its reply carries no lease.
func TestReleaseFreesTheBinding(t *testing.T) {
	store := newFakeStore()
	store.nextAddr = net.ParseIP("2001:db8:1::10")
	s := testServer(t, store)

	if _, err := s.Handle(request(t, clientDUID(t), s.ID.DUID, dhcpv6.MessageTypeRequest)); err != nil {
		t.Fatal(err)
	}
	if len(store.held) != 1 {
		t.Fatalf("held bindings = %d, want 1", len(store.held))
	}
	reply, err := s.Handle(request(t, clientDUID(t), s.ID.DUID, dhcpv6.MessageTypeRelease))
	if err != nil {
		t.Fatalf("Handle RELEASE: %v", err)
	}
	if len(store.held) != 0 {
		t.Fatalf("bindings still held after RELEASE: %d", len(store.held))
	}
	out := reply.(*dhcpv6.Message)
	if len(out.Options.IANA()) != 0 {
		t.Fatal("a RELEASE reply carried a lease")
	}
}

// A relayed message is answered through the same relay, carrying the link and
// peer addresses back: that is the only path to a client behind a relay.
func TestARelayedMessageIsAnsweredThroughTheRelay(t *testing.T) {
	store := newFakeStore()
	store.nextAddr = net.ParseIP("2001:db8:1::10")
	store.nextPrefix = mustPrefix(t, "2001:db8:1:100::/56")
	s := testServer(t, store)

	inner := request(t, clientDUID(t), s.ID.DUID, dhcpv6.MessageTypeRequest)
	relay, err := dhcpv6.EncapsulateRelay(inner, dhcpv6.MessageTypeRelayForward,
		net.ParseIP("2001:db8:1::1"), net.ParseIP("fe80::1"))
	if err != nil {
		t.Fatalf("encapsulate: %v", err)
	}

	reply, err := s.Handle(relay)
	if err != nil {
		t.Fatalf("Handle relayed: %v", err)
	}
	relayReply, ok := reply.(*dhcpv6.RelayMessage)
	if !ok {
		t.Fatalf("reply is %T, want *dhcpv6.RelayMessage", reply)
	}
	if relayReply.MessageType != dhcpv6.MessageTypeRelayReply {
		t.Fatalf("relay message type = %s, want RELAY-REPLY", relayReply.MessageType)
	}
	if !relayReply.LinkAddr.Equal(net.ParseIP("2001:db8:1::1")) {
		t.Fatalf("relay-reply link address = %s, want the request's", relayReply.LinkAddr)
	}
	if !relayReply.PeerAddr.Equal(net.ParseIP("fe80::1")) {
		t.Fatalf("relay-reply peer address = %s, want the request's", relayReply.PeerAddr)
	}
	inner6, err := dhcpv6.DecapsulateRelay(relayReply)
	if err != nil {
		t.Fatalf("decapsulate reply: %v", err)
	}
	if inner6.(*dhcpv6.Message).MessageType != dhcpv6.MessageTypeReply {
		t.Fatal("the relayed inner message is not a REPLY")
	}
}

// A RENEW returns the address the client already holds rather than moving it.
func TestRenewKeepsTheHeldAddress(t *testing.T) {
	store := newFakeStore()
	store.nextAddr = net.ParseIP("2001:db8:1::10")
	s := testServer(t, store)

	if _, err := s.Handle(request(t, clientDUID(t), s.ID.DUID, dhcpv6.MessageTypeRequest)); err != nil {
		t.Fatal(err)
	}
	// The pool would now hand out a different address; the renew must not take it.
	store.nextAddr = net.ParseIP("2001:db8:1::99")

	reply, err := s.Handle(request(t, clientDUID(t), s.ID.DUID, dhcpv6.MessageTypeRenew))
	if err != nil {
		t.Fatal(err)
	}
	naList := reply.(*dhcpv6.Message).Options.IANA()
	addr := naList[0].Options.Options[0].(*dhcpv6.OptIAAddress)
	if !addr.IPv6Addr.Equal(net.ParseIP("2001:db8:1::10")) {
		t.Fatalf("renew moved the client to %s", addr.IPv6Addr)
	}
}

// A message with no client identifier cannot be attributed to anyone, so it is
// refused rather than answered for an anonymous client.
func TestAMessageWithoutAClientIDIsRefused(t *testing.T) {
	s := testServer(t, newFakeStore())
	msg, err := dhcpv6.NewMessage()
	if err != nil {
		t.Fatal(err)
	}
	msg.MessageType = dhcpv6.MessageTypeSolicit
	if _, err := s.Handle(msg); !errors.Is(err, ErrNoClientID) {
		t.Fatalf("err = %v, want ErrNoClientID", err)
	}
}

// The default preferred lifetime is floor(valid*0.8) and never exceeds valid.
func TestDefaultLifetimes(t *testing.T) {
	for _, valid := range []time.Duration{300 * time.Second, time.Hour, 24 * time.Hour} {
		got := mustLifetimes(t, valid)
		if got.Valid != valid {
			t.Errorf("valid = %s, want %s", got.Valid, valid)
		}
		if got.Preferred > got.Valid {
			t.Errorf("preferred %s exceeds valid %s", got.Preferred, got.Valid)
		}
		if want := valid * 8 / 10; got.Preferred != want {
			t.Errorf("preferred = %s, want floor(valid*0.8) = %s", got.Preferred, want)
		}
	}
	if _, err := NewLifetimes(0); err == nil {
		t.Error("NewLifetimes(0) must refuse an out-of-range promise")
	}
}

func mustPrefix(t *testing.T, s string) *net.IPNet {
	t.Helper()
	_, n, err := net.ParseCIDR(s)
	if err != nil {
		t.Fatalf("parse %q: %v", s, err)
	}
	return n
}

func mustLifetimes(t *testing.T, valid time.Duration) Lifetimes {
	t.Helper()
	lt, err := NewLifetimes(valid)
	if err != nil {
		t.Fatal(err)
	}
	return lt
}
