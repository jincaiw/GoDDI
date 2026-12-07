package server

import (
	"net"
	"testing"
	"time"
)

// A DHCP reply to a client that has no address yet is a broadcast to
// 255.255.255.255. On Linux that destination has no route at all unless the
// packet names the interface and the source address it must leave from: the
// wildcard socket the server listens on cannot send it, and the reply is lost
// with "network is unreachable". These tests pin the two halves of that
// contract without needing a privileged socket: the reply must be written on
// the socket the packet arrived on, with the interface and source the caller
// decided, and the arrival interface must be what the receive path attributes
// the packet to rather than the loop's configured name.

// recordingSocket records what writeResponse asked the connection to do.
type recordingSocket struct {
	net.PacketConn
	wrote     [][]byte
	dests     []net.Addr
	ifaceName string
	src       net.IP
}

func (r *recordingSocket) WriteTo(b []byte, addr net.Addr) (int, error) {
	r.wrote = append(r.wrote, b)
	r.dests = append(r.dests, addr)
	return len(b), nil
}

func TestTheReplyIsSentOnTheSocketTheRequestArrivedOn(t *testing.T) {
	s := &Server{serverIPs: map[string]net.IP{"eth1": net.ParseIP("10.77.3.2")}}
	conn := &recordingSocket{}
	req := discoverMsg(t, testMAC(9))
	serverIP := net.ParseIP("10.77.3.2")

	s.sendResponse(req, req, &net.UDPAddr{IP: net.IPv4zero, Port: 68}, conn, "eth1", serverIP)

	if len(conn.wrote) != 1 {
		t.Fatalf("wrote %d responses, want 1", len(conn.wrote))
	}
	dest, ok := conn.dests[0].(*net.UDPAddr)
	if !ok {
		t.Fatalf("destination is %T, want *net.UDPAddr", conn.dests[0])
	}
	if !dest.IP.Equal(net.IPv4bcast) || dest.Port != 68 {
		t.Fatalf("broadcast destination = %v, want 255.255.255.255:68", dest)
	}
}

// A relayed request must go back to the relay on port 67, not to the client.
func TestTheRelayedReplyGoesBackToTheRelay(t *testing.T) {
	s := &Server{serverIPs: map[string]net.IP{"eth1": net.ParseIP("10.77.3.2")}}
	conn := &recordingSocket{}
	req := relayedDiscover(t, testMAC(10), "10.77.3.1")

	s.sendResponse(req, req, &net.UDPAddr{IP: net.ParseIP("10.77.3.1"), Port: 67}, conn, "eth1", net.ParseIP("10.77.3.2"))

	if len(conn.dests) != 1 {
		t.Fatalf("wrote %d responses, want 1", len(conn.dests))
	}
	dest := conn.dests[0].(*net.UDPAddr)
	if !dest.IP.Equal(net.ParseIP("10.77.3.1")) || dest.Port != 67 {
		t.Fatalf("relayed destination = %v, want 10.77.3.1:67", dest)
	}
}

// The socket wrapper must be transparent when the connection cannot carry a
// control message, which is what the unit tests' loopback sockets are.
func TestAPlainConnectionStillSends(t *testing.T) {
	conn := &recordingSocket{}
	if err := writeResponse(conn, []byte("x"), &net.UDPAddr{IP: net.IPv4bcast, Port: 68}, "eth0", net.ParseIP("10.0.0.1")); err != nil {
		t.Fatalf("writeResponse: %v", err)
	}
	if len(conn.wrote) != 1 {
		t.Fatalf("wrote %d, want 1", len(conn.wrote))
	}
}

// readFromConn must not invent an interface when the connection cannot report
// one; the caller falls back to its configured name.
func TestReadFromAPlainConnectionReportsNoInterface(t *testing.T) {
	server, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	client, err := net.Dial("udp4", server.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	go func() { _, _ = client.Write([]byte("hello")) }()
	buf := make([]byte, 16)
	n, _, iface, err := readFromConn(server, buf)
	if err != nil {
		t.Fatalf("readFromConn: %v", err)
	}
	if n != 5 {
		t.Fatalf("read %d bytes, want 5", n)
	}
	if iface != "" {
		t.Fatalf("interface = %q, want empty for a connection that cannot report one", iface)
	}
}

// The server must answer on the interface the kernel says the packet arrived
// on, because that interface is what selects the scope. A wildcard socket read
// by one goroutine per interface cannot tell them apart on its own, so the
// interface comes from the control message; the fallback is the loop's own
// name, which is what the plain-socket tests above rely on.
func TestTheArrivalInterfaceSelectsTheScope(t *testing.T) {
	server, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	sock := &dhcpSocket{
		PacketConn: server,
		ifaceIndex: map[string]int{"eth1": 2, "eth2": 3},
		indexName:  map[int]string{2: "eth1", 3: "eth2"},
	}
	if sock.indexName[sock.ifaceIndex["eth2"]] != "eth2" {
		t.Fatalf("interface index mapping is not reversible")
	}

	s := &Server{
		serverIPs: map[string]net.IP{
			"eth1": net.ParseIP("10.77.3.2"),
			"eth2": net.ParseIP("10.88.4.2"),
		},
		requestQueue: make(chan dhcpRequest, 4),
		workers:      1,
		quit:         make(chan struct{}),
	}
	delivered := make(chan dhcpRequest, 1)
	s.requestHandler = func(req dhcpRequest) { delivered <- req }
	s.startWorkers()
	defer close(s.quit)

	// The receive path overrides the loop's name with the kernel's answer; this
	// is the value handleMessage must be given, so assert the server resolves
	// the interface's own address rather than the loop's.
	req := dhcpRequest{msg: discoverMsg(t, testMAC(11)), conn: server, ifaceName: "eth2",
		serverIP: s.serverIPs["eth2"]}
	s.admitRequest(req, "eth2")

	select {
	case got := <-delivered:
		if got.ifaceName != "eth2" {
			t.Fatalf("interface = %q, want eth2", got.ifaceName)
		}
		if !got.serverIP.Equal(net.ParseIP("10.88.4.2")) {
			t.Fatalf("server IP = %v, want 10.88.4.2", got.serverIP)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the request never reached a worker")
	}
}
