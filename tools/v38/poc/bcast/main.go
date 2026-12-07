package main

import (
	"fmt"
	"net"
	"time"

	"golang.org/x/net/ipv4"
)

func main() {
	// 1. wildcard socket, plain WriteTo broadcast
	w, err := net.ListenPacket("udp4", "0.0.0.0:67")
	if err != nil {
		fmt.Println("listen:", err)
		return
	}
	_, err = w.WriteTo([]byte("x"), &net.UDPAddr{IP: net.IPv4bcast, Port: 68})
	fmt.Println("plain wildcard broadcast:", err)

	// 2. same socket via ipv4 control message with Src set
	pc := ipv4.NewPacketConn(w)
	iface, err := net.InterfaceByName("eth0")
	if err != nil {
		fmt.Println("iface:", err)
		return
	}
	addrs, _ := iface.Addrs()
	var src net.IP
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil {
			src = n.IP.To4()
		}
	}
	cm := &ipv4.ControlMessage{IfIndex: iface.Index, Src: src}
	_, err = pc.WriteTo([]byte("x"), cm, &net.UDPAddr{IP: net.IPv4bcast, Port: 68})
	fmt.Println("pktinfo broadcast:", err)

	// 3. can a second socket bind the specific IP:67?
	w2, err := net.ListenPacket("udp4", src.String()+":67")
	fmt.Println("bind specific :67:", err)
	if err == nil {
		w2.Close()
	}
	_ = time.Now
}
