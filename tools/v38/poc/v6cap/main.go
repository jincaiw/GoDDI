// Independent DHCPv6 probe: sends a real SOLICIT and prints every field of the
// ADVERTISE and REPLY, so the assertion is about bytes on the wire rather than
// about the server's own log or its own client library.
package main

import (
	"encoding/hex"
	"flag"
	"fmt"
	"net"
	"os"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv6"
	"github.com/insomniacslk/dhcp/iana"
	"golang.org/x/net/ipv6"
)

func summarize(m *dhcpv6.Message) map[string]any {
	out := map[string]any{
		"type": m.MessageType.String(),
		"options": func() []string {
			var codes []string
			for _, o := range m.Options.Options {
				codes = append(codes, o.Code().String())
			}
			return codes
		}(),
	}
	var na []map[string]any
	for _, ia := range m.Options.IANA() {
		entry := map[string]any{
			"iaid": hex.EncodeToString(ia.IaId[:]),
			"t1":   ia.T1.Seconds(),
			"t2":   ia.T2.Seconds(),
		}
		if sc := ia.Options.Status(); sc != nil {
			entry["status"] = sc.StatusCode.String()
		}
		for _, inner := range ia.Options.Options {
			if a, ok := inner.(*dhcpv6.OptIAAddress); ok {
				entry["address"] = a.IPv6Addr.String()
				entry["preferred"] = a.PreferredLifetime.Seconds()
				entry["valid"] = a.ValidLifetime.Seconds()
			}
		}
		na = append(na, entry)
	}
	if na != nil {
		out["ia_na"] = na
	}
	var pd []map[string]any
	for _, ia := range m.Options.IAPD() {
		entry := map[string]any{
			"iaid": hex.EncodeToString(ia.IaId[:]),
			"t1":   ia.T1.Seconds(),
			"t2":   ia.T2.Seconds(),
		}
		if sc := ia.Options.Status(); sc != nil {
			entry["status"] = sc.StatusCode.String()
		}
		for _, inner := range ia.Options.Options {
			if p, ok := inner.(*dhcpv6.OptIAPrefix); ok {
				entry["prefix"] = p.Prefix.String()
				entry["preferred"] = p.PreferredLifetime.Seconds()
				entry["valid"] = p.ValidLifetime.Seconds()
			}
		}
		pd = append(pd, entry)
	}
	if pd != nil {
		out["ia_pd"] = pd
	}
	if d := m.Options.DNS(); len(d) > 0 {
		var s []string
		for _, ip := range d {
			s = append(s, ip.String())
		}
		out["dns"] = s
	}
	return out
}

func main() {
	ifaceName := flag.String("iface", "eth0", "interface")
	wait := flag.Duration("wait", 6*time.Second, "reply wait")
	mode := flag.String("mode", "dora", "dora | info | relay")
	flag.Parse()

	iface, err := net.InterfaceByName(*ifaceName)
	if err != nil {
		fmt.Fprintln(os.Stderr, "interface:", err)
		os.Exit(2)
	}
	conn, err := net.ListenPacket("udp6", "[::]:546")
	if err != nil {
		fmt.Fprintln(os.Stderr, "bind :546:", err)
		os.Exit(2)
	}
	defer conn.Close()
	pc := ipv6.NewPacketConn(conn)
	if err := pc.SetControlMessage(ipv6.FlagInterface, true); err != nil {
		fmt.Fprintln(os.Stderr, "control message:", err)
	}
	group := &net.UDPAddr{IP: net.ParseIP("ff02::1:2")}
	_ = pc.JoinGroup(iface, group)
	dest := &net.UDPAddr{IP: net.ParseIP("ff02::1:2"), Port: 547, Zone: iface.Name}

	duid := &dhcpv6.DUIDLL{HWType: iana.HWTypeEthernet,
		LinkLayerAddr: iface.HardwareAddr}
	iaid := [4]byte{0, 0, 0, 9}

	out := map[string]any{"iface": *ifaceName, "mode": *mode, "duid": hex.EncodeToString(duid.ToBytes())}

	sendRecv := func(msg *dhcpv6.Message) *dhcpv6.Message {
		if _, err := pc.WriteTo(msg.ToBytes(),
			&ipv6.ControlMessage{IfIndex: iface.Index}, dest); err != nil {
			fmt.Fprintln(os.Stderr, "send:", err)
			os.Exit(2)
		}
		buf := make([]byte, 65535)
		deadline := time.Now().Add(*wait)
		for {
			_ = conn.SetReadDeadline(deadline)
			n, _, _, err := pc.ReadFrom(buf)
			if err != nil {
				return nil
			}
			reply, err := dhcpv6.FromBytes(buf[:n])
			if err != nil {
				continue
			}
			if m, ok := reply.(*dhcpv6.Message); ok {
				return m
			}
		}
	}

	switch *mode {
	case "dora":
		sol, err := dhcpv6.NewMessage()
		if err != nil {
			panic(err)
		}
		sol.MessageType = dhcpv6.MessageTypeSolicit
		sol.AddOption(dhcpv6.OptClientID(duid))
		sol.AddOption(&dhcpv6.OptIANA{IaId: iaid})
		sol.AddOption(&dhcpv6.OptIAPD{IaId: iaid})
		sol.AddOption(dhcpv6.OptRequestedOption(dhcpv6.OptionDNSRecursiveNameServer))
		adv := sendRecv(sol)
		if adv == nil {
			out["error"] = "no ADVERTISE"
			break
		}
		out["advertise"] = summarize(adv)
		req, err := dhcpv6.NewMessage()
		if err != nil {
			panic(err)
		}
		req.MessageType = dhcpv6.MessageTypeRequest
		req.AddOption(dhcpv6.OptClientID(duid))
		req.AddOption(dhcpv6.OptServerID(adv.Options.ServerID()))
		req.AddOption(&dhcpv6.OptIANA{IaId: iaid})
		req.AddOption(&dhcpv6.OptIAPD{IaId: iaid})
		if reply := sendRecv(req); reply != nil {
			out["reply"] = summarize(reply)
		} else {
			out["error"] = "no REPLY"
		}
	case "info":
		msg, err := dhcpv6.NewMessage()
		if err != nil {
			panic(err)
		}
		msg.MessageType = dhcpv6.MessageTypeInformationRequest
		msg.AddOption(dhcpv6.OptClientID(duid))
		msg.AddOption(dhcpv6.OptRequestedOption(dhcpv6.OptionDNSRecursiveNameServer))
		if reply := sendRecv(msg); reply != nil {
			out["reply"] = summarize(reply)
		} else {
			out["error"] = "no REPLY"
		}
	}
	fmt.Printf("%v\n", out)
}
