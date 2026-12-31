package server6

import (
	"context"
	"database/sql"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv6"
	"golang.org/x/net/ipv6"
)

// Only loopback and ephemeral ports are used. This exercises the serving
// packet loop and real SQLite durability without advertising on the LAN.
func labSocket(t *testing.T, store *SQLStore) (*Server, net.Conn, func()) {
	t.Helper()
	iface, err := net.InterfaceByName("lo")
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.ListenPacket("udp6", "[::1]:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	pc := ipv6.NewPacketConn(conn)
	if err = pc.SetControlMessage(ipv6.FlagInterface, true); err != nil {
		t.Fatal(err)
	}
	client, err := net.Dial("udp6", conn.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	srv := testServer(t, store)
	srv.ID, err = store.ServerID(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	srv.Listening = new(atomic.Bool)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- srv.servePackets(ctx, pc, map[int]string{iface.Index: iface.Name}) }()
	stop := sync.OnceFunc(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil || srv.Listening.Load() {
				t.Errorf("shutdown %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Error("IPv6 listener did not stop")
		}
	})
	t.Cleanup(stop)
	return srv, client, stop
}

func exchangeDual(t *testing.T, s *Server, client net.Conn, typ dhcpv6.MessageType) {
	t.Helper()
	msg, err := dhcpv6.NewMessage()
	if err != nil {
		t.Fatal(err)
	}
	msg.MessageType = typ
	duid := clientDUID(t)
	msg.AddOption(dhcpv6.OptClientID(duid))
	if typ != dhcpv6.MessageTypeSolicit && typ != dhcpv6.MessageTypeRebind {
		msg.AddOption(dhcpv6.OptServerID(s.ID.DUID))
	}
	id := [4]byte{0xfe, 0x01, 0xff, 0x37}
	na := &dhcpv6.OptIANA{IaId: id}
	pd := &dhcpv6.OptIAPD{IaId: id}
	addr := "2001:db8:1::10"
	prefix := "2001:db8:1:100::/56"
	if typ != dhcpv6.MessageTypeSolicit {
		na.Options.Options = []dhcpv6.Option{&dhcpv6.OptIAAddress{IPv6Addr: net.ParseIP(addr)}}
		pd.Options.Options = []dhcpv6.Option{&dhcpv6.OptIAPrefix{Prefix: mustPrefix(t, prefix)}}
	}
	msg.AddOption(na)
	msg.AddOption(pd)
	if err = client.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err = client.Write(msg.ToBytes()); err != nil {
		t.Fatal(err)
	}
	data := make([]byte, 4096)
	n, err := client.Read(data)
	if err != nil {
		t.Fatal(typ, err)
	}
	raw, err := dhcpv6.FromBytes(data[:n])
	if err != nil {
		t.Fatal(typ, err)
	}
	got, ok := raw.(*dhcpv6.Message)
	want := dhcpv6.MessageTypeReply
	if typ == dhcpv6.MessageTypeSolicit {
		want = dhcpv6.MessageTypeAdvertise
	}
	if !ok || got.MessageType != want || got.TransactionID != msg.TransactionID || !duidEqual(got.Options.ServerID(), s.ID.DUID) || !duidEqual(got.Options.ClientID(), duid) {
		t.Fatal("reply identity", typ, raw)
	}
	nas, pds := got.Options.IANA(), got.Options.IAPD()
	if typ == dhcpv6.MessageTypeRelease {
		if len(nas)+len(pds) != 0 {
			t.Fatal("release returned a resource")
		}
		t.Logf("%s → %s, no leases", typ, want)
		return
	}
	if len(nas) != 1 || len(pds) != 1 || nas[0].IaId != id || pds[0].IaId != id || len(nas[0].Options.Options) != 1 || len(pds[0].Options.Options) != 1 {
		t.Fatal(typ, got)
	}
	a, aok := nas[0].Options.Options[0].(*dhcpv6.OptIAAddress)
	p, pok := pds[0].Options.Options[0].(*dhcpv6.OptIAPrefix)
	if !aok || !pok || a.IPv6Addr.String() != addr || p.Prefix.String() != prefix || a.ValidLifetime != time.Hour || p.ValidLifetime != time.Hour || p.PreferredLifetime > p.ValidLifetime || a.PreferredLifetime > a.ValidLifetime || nas[0].T1 >= nas[0].T2 || pds[0].T1 >= pds[0].T2 {
		t.Fatal(typ, got)
	}
	t.Logf("%s → %s, IA_NA %s, IA_PD %s, IAID %x", typ, want, addr, prefix, id)
}

func TestDualIAWireRenewRebindRestartRelease(t *testing.T) {
	c, db, store := dualPools(t)
	var seq int
	var name, path string
	if err := db.QueryRow("PRAGMA database_list").Scan(&seq, &name, &path); err != nil {
		t.Fatal(err)
	}
	check := func(status string, expected, generation int) {
		t.Helper()
		var n int
		err := db.QueryRow(`SELECT count(*) FROM dhcp_v6_bindings WHERE scope_id='east' AND iaid=? AND status=? AND generation=?
   AND changed_at IS NOT NULL AND ((pool_id='na-east' AND ia_kind='na' AND prefix_len=128)
    OR (pool_id='pd-east' AND ia_kind='pd' AND prefix_len=56))`, uint32(0xfe01ff37), status, generation).Scan(&n)
		if err != nil || n != expected {
			t.Fatal(status, n, expected, generation, err)
		}
	}
	srv, client, stop := labSocket(t, store)
	before := srv.ID.DUID
	exchangeDual(t, srv, client, dhcpv6.MessageTypeSolicit)
	check("active", 0, 1)
	exchangeDual(t, srv, client, dhcpv6.MessageTypeRequest)
	check("active", 2, 1)
	exchangeDual(t, srv, client, dhcpv6.MessageTypeRenew)
	check("active", 2, 2)
	stop()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	var err error
	db, err = sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store, err = NewSQLStore(c, db)
	if err != nil {
		t.Fatal(err)
	}
	t.Log("reopened serving store and restarted listener")
	check("active", 2, 2)
	srv, client, stop = labSocket(t, store)
	if !duidEqual(before, srv.ID.DUID) {
		t.Fatal("listener changed its DUID on restart")
	}
	exchangeDual(t, srv, client, dhcpv6.MessageTypeRebind)
	check("active", 2, 3)
	exchangeDual(t, srv, client, dhcpv6.MessageTypeRelease)
	check("released", 2, 4)
	exchangeDual(t, srv, client, dhcpv6.MessageTypeRequest)
	check("active", 2, 1)
	check("released", 2, 4)
	stop()
}
