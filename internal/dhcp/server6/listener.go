package server6

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv6"
	"golang.org/x/net/ipv6"
)

// ListenAndServe binds the standard DHCPv6 server port and answers packets on
// the listed interfaces.
//
// It binds once on the wildcard address, exactly like the v4 server: binding
// [ip]:547 once per interface is impossible because the second bind would get
// EADDRINUSE. The packet's arrival interface is read from the control message
// and is the only interface a reply is allowed to leave through.
//
// This is the real wire path: standard ports, real sockets, real bytes. There
// is no high-port stand-in and no in-process mock.
func (s *Server) ListenAndServe(ctx context.Context, interfaces []string) error {
	conn, err := net.ListenPacket("udp6", "[::]:547")
	if err != nil {
		return fmt.Errorf("dhcpv6 listen on :547: %w", err)
	}
	defer conn.Close()

	pc := ipv6.NewPacketConn(conn)
	if err := pc.SetControlMessage(ipv6.FlagInterface, true); err != nil {
		return fmt.Errorf("dhcpv6 control message: %w", err)
	}
	allowed := make(map[int]string, len(interfaces))
	for _, name := range interfaces {
		iface, err := net.InterfaceByName(name)
		if err != nil {
			return fmt.Errorf("dhcpv6 interface %s: %w", name, err)
		}
		// All_DHCP_Relay_Agents_and_Servers and All_DHCP_Servers. Solicits from
		// clients without a relay go to the link-local group; relay forwards go
		// to the site-local one.
		allowed[iface.Index] = name
		for _, group := range []net.IP{
			net.ParseIP("ff02::1:2"), net.ParseIP("ff05::1:3"),
		} {
			if err := pc.JoinGroup(iface, &net.UDPAddr{IP: group}); err != nil {
				return fmt.Errorf("dhcpv6 join %s on %s: %w", group, name, err)
			}
		}
	}

	return s.servePackets(ctx, pc, allowed)
}

// servePackets also runs on an isolated IPv6 loopback socket in the wire
// tests. Cancellation stops the reader and the sweeper before the DB closes.
func (s *Server) servePackets(ctx context.Context, pc *ipv6.PacketConn, allowed map[int]string) error {
	if len(allowed) == 0 {
		return errors.New("DHCPv6 requires at least one allowed interface")
	}
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(ctx, func() { _ = pc.Close() })
	defer stop()
	if s.Listening != nil {
		s.Listening.Store(true)
		defer s.Listening.Store(false)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if n, err := s.ExpireBindings(); err != nil {
					slog.Error("DHCPv6: failed to expire bindings", "error", err)
				} else if n > 0 {
					slog.Info("DHCPv6: expired bindings returned to the pool", "count", n)
				}
			}
		}
	}()
	defer func() { cancel(); <-done }()
	buf := make([]byte, 65535)
	for {
		n, cm, rawSrc, err := pc.ReadFrom(buf)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return fmt.Errorf("dhcpv6 read: %w", err)
		}
		if cm == nil || allowed[cm.IfIndex] == "" {
			continue
		}
		ifaceName := allowed[cm.IfIndex]
		msg, err := dhcpv6.FromBytes(buf[:n])
		if err != nil {
			// An unparseable datagram is not a client. Counting it and staying
			// alive is the only safe answer: reflecting an error at a spoofed
			// source would make the server an amplifier.
			slog.Debug("dhcpv6: dropped an unparseable datagram", "source", rawSrc.String(), "error", err)
			continue
		}
		// Interface, source and relay link-address come from the socket and
		// validated relay header. None is taken from the client's options.
		target := s
		// Link CIDRs alone are not proof of an authorized relay source.
		// Only an explicit ingress table can admit relay traffic.
		if s.Ingress == nil {
			if msg.IsRelay() {
				continue
			}
			if sqlStore, ok := s.Store.(*SQLStore); ok {
				scoped := sqlStore.onInterface(ifaceName)
				if scoped == nil {
					continue
				}
				copyOf := *s
				copyOf.Store = scoped
				target = &copyOf
			}
		}
		var link net.IP
		if relay, ok := msg.(*dhcpv6.RelayMessage); ok {
			link = relay.LinkAddr
		}
		srcAddr, _ := rawSrc.(*net.UDPAddr)
		var source net.IP
		if srcAddr != nil {
			source = srcAddr.IP
		}
		reply, err := target.HandleFrom(msg, ifaceName, link, source)
		if err != nil {
			slog.Warn("dhcpv6: could not answer", "source", rawSrc.String(), "error", err)
			continue
		}
		if reply == nil {
			continue
		}
		src, ok := rawSrc.(*net.UDPAddr)
		if !ok {
			slog.Warn("dhcpv6: unexpected source address type", "type", fmt.Sprintf("%T", rawSrc))
			continue
		}
		dest := src
		ctrl := &ipv6.ControlMessage{IfIndex: cm.IfIndex, Src: nil}
		if _, err := pc.WriteTo(reply.ToBytes(), ctrl, dest); err != nil {
			slog.Warn("dhcpv6: failed to send reply", "dest", dest.String(), "error", err)
		}
	}
}
