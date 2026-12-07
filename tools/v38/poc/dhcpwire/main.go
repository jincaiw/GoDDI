// Independent DHCPv4 protocol client used as V3.8 M2 wire evidence.
//
// It is deliberately not the server's own code: it builds DISCOVER/REQUEST
// packets with insomniacslk/dhcp, sends them from a chosen interface and MAC,
// and prints every field of the reply so the assertion is about the bytes on
// the wire rather than about the server's log.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"os"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"golang.org/x/net/ipv4"
)

type reply struct {
	Type        string            `json:"type"`
	YourIP      string            `json:"yiaddr"`
	ServerIP    string            `json:"siaddr"`
	ServerID    string            `json:"server_id"`
	LeaseTime   uint32            `json:"lease_time"`
	SubnetMask  string            `json:"subnet_mask"`
	Router      string            `json:"router"`
	DNS         []string          `json:"dns"`
	DomainName  string            `json:"domain_name"`
	Hostname    string            `json:"hostname"`
	Message     string            `json:"message"`
	Options     map[string]string `json:"options"`
	BroadcastOK bool              `json:"broadcast_flag"`
	ClientMAC   string            `json:"client_mac"`
	XID         string            `json:"xid"`
}

func summarize(p *dhcpv4.DHCPv4) reply {
	r := reply{
		Type:      p.MessageType().String(),
		YourIP:    p.YourIPAddr.String(),
		ServerIP:  p.ServerIPAddr.String(),
		ClientMAC: p.ClientHWAddr.String(),
		XID:       fmt.Sprintf("%x", p.TransactionID[:]),
		Options:   map[string]string{},
	}
	if sid := p.ServerIdentifier(); sid != nil {
		r.ServerID = sid.String()
	}
	if lt := p.IPAddressLeaseTime(0); lt > 0 {
		r.LeaseTime = uint32(lt.Seconds())
	}
	if m := p.SubnetMask(); m != nil {
		r.SubnetMask = m.String()
	}
	for _, rt := range p.Router() {
		r.Router = rt.String()
	}
	for _, d := range p.DNS() {
		r.DNS = append(r.DNS, d.String())
	}
	r.DomainName = p.DomainName()
	r.Hostname = p.HostName()
	r.Message = p.Message()
	r.BroadcastOK = p.IsBroadcast()
	for code, value := range p.Options {
		if code != uint8(dhcpv4.OptionEnd) && code != uint8(dhcpv4.OptionPad) {
			r.Options[fmt.Sprintf("%d", uint16(code))] = fmt.Sprintf("%x", value)
		}
	}
	return r
}

func main() {
	ifaceName := flag.String("iface", "eth0", "interface to send on")
	mac := flag.String("mac", "02:00:00:00:aa:01", "client MAC")
	mode := flag.String("mode", "dora", "dora | discover | request | renew | rebind | release | decline")
	requestIP := flag.String("ip", "", "address to request/renew")
	serverID := flag.String("server-id", "", "server identifier to address")
	giaddr := flag.String("giaddr", "", "relay agent address to set")
	secs := flag.Duration("wait", 5*time.Second, "how long to wait for a reply")
	listen := flag.String("listen", "0.0.0.0:68", "local port to bind (a relay listens on 67)")
	dest := flag.String("dest", "255.255.255.255:67", "where to send; a loopback lab uses 127.0.0.1:67 because lo0 has no broadcast")
	bcastFlag := flag.Bool("bcast-flag", true, "set the DHCP broadcast flag; on lo0 the whole 127/8 is local, so clearing it makes the server unicast the reply")
	clientIPFlag := flag.String("client-ip", "", "ciaddr to put in the message; a loopback lab uses 127.0.0.1 so the server replies by unicast")
	flag.Parse()

	iface, err := net.InterfaceByName(*ifaceName)
	if err != nil {
		fmt.Fprintln(os.Stderr, "interface:", err)
		os.Exit(2)
	}
	hw, err := net.ParseMAC(*mac)
	if err != nil {
		fmt.Fprintln(os.Stderr, "mac:", err)
		os.Exit(2)
	}

	conn, err := net.ListenPacket("udp4", *listen)
	if err != nil {
		fmt.Fprintln(os.Stderr, "bind :68:", err)
		os.Exit(2)
	}
	defer conn.Close()
	pc := ipv4.NewPacketConn(conn)
	if err := pc.SetControlMessage(ipv4.FlagInterface, true); err != nil {
		fmt.Fprintln(os.Stderr, "control message:", err)
	}
	_ = pc.JoinGroup(iface, &net.UDPAddr{IP: net.IPv4bcast})

	out := map[string]any{"mode": *mode, "iface": *ifaceName, "mac": *mac}

	withClientIP := func() dhcpv4.Modifier {
		if *clientIPFlag == "" {
			return func(*dhcpv4.DHCPv4) {}
		}
		return dhcpv4.WithClientIP(net.ParseIP(*clientIPFlag))
	}

	send := func(p *dhcpv4.DHCPv4, dest *net.UDPAddr) {
		p.ClientHWAddr = hw
		if *giaddr != "" {
			p.GatewayIPAddr = net.ParseIP(*giaddr)
		}
		p.UpdateOption(dhcpv4.OptMaxMessageSize(1500))
		if _, err := pc.WriteTo(p.ToBytes(), &ipv4.ControlMessage{IfIndex: iface.Index, Src: nil}, dest); err != nil {
			fmt.Fprintln(os.Stderr, "send:", err)
			os.Exit(2)
		}
	}
	recv := func() *dhcpv4.DHCPv4 {
		buf := make([]byte, 1500)
		deadline := time.Now().Add(*secs)
		for {
			_ = conn.SetReadDeadline(deadline)
			n, _, _, err := pc.ReadFrom(buf)
			if err != nil {
				return nil
			}
			p, err := dhcpv4.FromBytes(buf[:n])
			if err != nil {
				continue
			}
			if p.TransactionID != xid {
				continue
			}
			// A relay listening on port 67 also receives its own broadcast
			// DISCOVER, so only a server reply counts.
			switch p.MessageType() {
			case dhcpv4.MessageTypeOffer, dhcpv4.MessageTypeAck, dhcpv4.MessageTypeNak:
				return p
			}
		}
	}

	udpDest, err := net.ResolveUDPAddr("udp4", *dest)
	if err != nil {
		fmt.Fprintln(os.Stderr, "dest:", err)
		os.Exit(2)
	}
	bcast := udpDest
	switch *mode {
	case "discover":
		d, _ := dhcpv4.New(dhcpv4.WithHwAddr(hw), dhcpv4.WithBroadcast(*bcastFlag),
			dhcpv4.WithOption(dhcpv4.OptMessageType(dhcpv4.MessageTypeDiscover)),
			dhcpv4.WithOption(dhcpv4.OptHostName("m2wire")),
			dhcpv4.WithOption(dhcpv4.OptClientIdentifier(hw)), withClientIP())
		xid = d.TransactionID
		send(d, bcast)
		if p := recv(); p != nil {
			out["reply"] = summarize(p)
		}
	case "dora":
		d, _ := dhcpv4.New(dhcpv4.WithHwAddr(hw), dhcpv4.WithBroadcast(*bcastFlag),
			dhcpv4.WithOption(dhcpv4.OptMessageType(dhcpv4.MessageTypeDiscover)),
			dhcpv4.WithOption(dhcpv4.OptHostName("m2wire")),
			dhcpv4.WithOption(dhcpv4.OptClientIdentifier(hw)), withClientIP())
		xid = d.TransactionID
		send(d, bcast)
		offer := recv()
		if offer == nil {
			out["error"] = "no OFFER"
			break
		}
		out["offer"] = summarize(offer)
		req, _ := dhcpv4.New(dhcpv4.WithHwAddr(hw), dhcpv4.WithBroadcast(*bcastFlag),
			dhcpv4.WithOption(dhcpv4.OptMessageType(dhcpv4.MessageTypeRequest)),
			dhcpv4.WithOption(dhcpv4.OptRequestedIPAddress(offer.YourIPAddr)),
			dhcpv4.WithOption(dhcpv4.OptServerIdentifier(offer.ServerIdentifier())),
			dhcpv4.WithOption(dhcpv4.OptClientIdentifier(hw)),
			dhcpv4.WithOption(dhcpv4.OptHostName("m2wire")), withClientIP())
		xid = req.TransactionID
		send(req, bcast)
		ack := recv()
		if ack != nil {
			out["ack"] = summarize(ack)
		} else {
			out["error"] = "no ACK/NAK"
		}
	case "request":
		ip := net.ParseIP(*requestIP)
		if ip == nil {
			fmt.Fprintln(os.Stderr, "-ip is required for request")
			os.Exit(2)
		}
		opts := []dhcpv4.Modifier{
			dhcpv4.WithHwAddr(hw), dhcpv4.WithBroadcast(*bcastFlag),
			dhcpv4.WithOption(dhcpv4.OptMessageType(dhcpv4.MessageTypeRequest)),
			dhcpv4.WithOption(dhcpv4.OptRequestedIPAddress(ip)),
			dhcpv4.WithOption(dhcpv4.OptClientIdentifier(hw)),
		}
		if *serverID != "" {
			opts = append(opts, dhcpv4.WithOption(dhcpv4.OptServerIdentifier(net.ParseIP(*serverID))))
		}
		req, _ := dhcpv4.New(append(opts, withClientIP())...)
		xid = req.TransactionID
		send(req, bcast)
		if p := recv(); p != nil {
			out["reply"] = summarize(p)
		} else {
			out["error"] = "no reply"
		}
	case "renew":
		// RENEWING names the address in ciaddr alone. RFC 2131 §4.3.2 forbids
		// option 50 in this state, and a message carrying both maps to no state
		// at all -- a correct server stays silent, which is what the earlier
		// version of this tool was measuring. It is sent unicast to the server
		// the client was told about, which is what makes it the T1 path.
		ip := net.ParseIP(*requestIP)
		req, _ := dhcpv4.New(dhcpv4.WithHwAddr(hw),
			dhcpv4.WithOption(dhcpv4.OptMessageType(dhcpv4.MessageTypeRequest)),
			dhcpv4.WithOption(dhcpv4.OptClientIdentifier(hw)), withClientIP())
		req.ClientIPAddr = ip
		xid = req.TransactionID
		send(req, bcast)
		if p := recv(); p != nil {
			out["reply"] = summarize(p)
		} else {
			out["error"] = "no reply"
		}
	case "rebind":
		// REBIND is the T2 state: the client has lost contact with the server
		// it was told about, so it broadcasts with no server identifier and
		// no requested address -- ciaddr alone names what it holds. Sending
		// this to a unicast destination would not be a REBIND at all.
		ip := net.ParseIP(*requestIP)
		req, _ := dhcpv4.New(dhcpv4.WithHwAddr(hw),
			dhcpv4.WithBroadcast(true),
			dhcpv4.WithOption(dhcpv4.OptMessageType(dhcpv4.MessageTypeRequest)),
			dhcpv4.WithOption(dhcpv4.OptClientIdentifier(hw)), withClientIP())
		req.ClientIPAddr = ip
		xid = req.TransactionID
		send(req, bcast)
		if p := recv(); p != nil {
			out["reply"] = summarize(p)
		} else {
			out["error"] = "no reply"
		}
	default:
		fmt.Fprintln(os.Stderr, "unknown mode", *mode)
		os.Exit(2)
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(out)
}

var xid dhcpv4.TransactionID
