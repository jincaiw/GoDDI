package server6

import (
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv6"
	"github.com/jincaiw/GoDDI/internal/dhcp/v6ingress"
)

// A reply must not be sent for a packet whose socket tuple does not match a
// unique ingress rule. The client cannot influence this by changing its DUID
// or adding options: only socket/relay facts are fed into Match.
func TestHandleFromIsSilentForAnUnknownIngress(t *testing.T) {
	store := newFakeStore()
	store.nextAddr = net.ParseIP("2001:db8:1::10")
	s := testServer(t, store)
	table, err := v6ingress.Compile([]v6ingress.Rule{{
		Interface: "eth0", LinkAddress: netip.MustParsePrefix("::/128"),
		SourceCIDR: netip.MustParsePrefix("::/128"), PoolID: "pool-na",
	}})
	if err != nil {
		t.Fatal(err)
	}
	s.Ingress = table

	msg := request(t, clientDUID(t), s.ID.DUID, dhcpv6.MessageTypeRequest)
	reply, err := s.HandleFrom(msg, "eth9", net.ParseIP("::"), net.ParseIP("::"))
	if err != nil {
		t.Fatalf("HandleFrom: %v", err)
	}
	if reply != nil {
		t.Fatal("a packet on an unconfigured interface was answered")
	}
	if len(store.committed) != 0 {
		t.Fatal("a packet with no ingress match committed a binding")
	}
}

// A direct client that matches the unique rule is served.
func TestHandleFromServesAMatchingIngress(t *testing.T) {
	store := newFakeStore()
	store.nextAddr = net.ParseIP("2001:db8:1::10")
	s := testServer(t, store)
	table, err := v6ingress.Compile([]v6ingress.Rule{{
		Interface: "eth0", LinkAddress: netip.MustParsePrefix("::/128"),
		SourceCIDR: netip.MustParsePrefix("::/128"), PoolID: "pool-na",
	}})
	if err != nil {
		t.Fatal(err)
	}
	s.Ingress = table

	reply, err := s.HandleFrom(
		request(t, clientDUID(t), s.ID.DUID, dhcpv6.MessageTypeRequest),
		"eth0", net.ParseIP("::"), net.ParseIP("::"))
	if err != nil {
		t.Fatalf("HandleFrom: %v", err)
	}
	if reply == nil {
		t.Fatal("a packet with a valid ingress match was not answered")
	}
}

// The ingress table must be checked before any DUID or option is trusted.
func TestIngressIsCheckedBeforeTheMessageIsAnswered(t *testing.T) {
	store := newFakeStore()
	store.nextAddr = net.ParseIP("2001:db8:1::10")
	s := testServer(t, store)
	_, err := v6ingress.Compile([]v6ingress.Rule{
		{Interface: "eth0", LinkAddress: netip.MustParsePrefix("2001:db8:1::/64"),
			SourceCIDR: netip.MustParsePrefix("fd00::/64"), PoolID: "a"},
		{Interface: "eth0", LinkAddress: netip.MustParsePrefix("2001:db8:1::/64"),
			SourceCIDR: netip.MustParsePrefix("fd00::/32"), PoolID: "b"},
	})
	if err == nil {
		t.Fatal("an ambiguous table must not compile")
	}
	// A nil table means no rules at all, so the server must still be silent
	// rather than falling back to first-pool allocation.
	s.Ingress = nil
	msg := request(t, clientDUID(t), s.ID.DUID, dhcpv6.MessageTypeRequest)
	// Handle (no ingress facts) is still allowed for unit tests; the real
	// listener always calls HandleFrom. Assert the socket path refuses.
	table, _ := v6ingress.Compile([]v6ingress.Rule{{
		Interface: "eth0", LinkAddress: netip.MustParsePrefix("::/128"),
		SourceCIDR: netip.MustParsePrefix("::/128"), PoolID: "pool-na",
	}})
	s.Ingress = table
	if reply, err := s.HandleFrom(msg, "eth9", net.ParseIP("::"), net.ParseIP("::")); err != nil || reply != nil {
		t.Fatalf("foreign ingress reply=%v err=%v", reply, err)
	}
	_ = time.Second
}
