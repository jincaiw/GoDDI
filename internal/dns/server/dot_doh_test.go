package server

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/miekg/dns"
)

// writeTestKeyPair mints a certificate for 127.0.0.1 and writes it to disk, the
// way a real deployment supplies one.
func writeTestKeyPair(t *testing.T, commonName string) (certFile, keyFile string, pool *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certFile = filepath.Join(dir, "cert.pem")
	keyFile = filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	pool = x509.NewCertPool()
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool.AddCert(cert)
	return certFile, keyFile, pool
}

// T013: a real DoT handshake must succeed and carry a real query. The point is
// that the listener is a working encrypted transport, not that it opens a
// socket.
func TestDoTCompletesARealHandshakeAndAnswers(t *testing.T) {
	certFile, keyFile, pool := writeTestKeyPair(t, "dot-test")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	// The same wrap production applies: the library does not wrap a supplied
	// listener in TLS itself.
	tlsCfg := mustLoadTLS(t, certFile, keyFile)
	srv := &dns.Server{
		Listener:  tls.NewListener(ln, tlsCfg),
		Net:       "tcp-tls",
		TLSConfig: tlsCfg,
		Handler: dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
			resp := new(dns.Msg)
			resp.SetReply(r)
			if len(r.Question) > 0 {
				resp.Answer = []dns.RR{&dns.A{
					Hdr: dns.RR_Header{Name: r.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60},
					A:   net.ParseIP("192.0.2.10"),
				}}
			}
			_ = w.WriteMsg(resp)
		}),
	}
	ready := make(chan struct{})
	go func() {
		close(ready)
		if err := srv.ActivateAndServe(); err != nil {
			t.Logf("serve: %v", err)
		}
	}()
	<-ready
	// The listener is bound before ActivateAndServe returns, but the TLS
	// handshake path is only ready once the serve loop is running. Retrying is
	// what a real client does; a fixed sleep would make this flaky.
	c := &dns.Client{
		Net:       "tcp-tls",
		TLSConfig: &tls.Config{RootCAs: pool, ServerName: "localhost", MinVersion: tls.VersionTLS12},
		Timeout:   3 * time.Second,
	}
	req := new(dns.Msg)
	req.SetQuestion("dot.example.", dns.TypeA)
	var resp *dns.Msg
	var exchangeErr error
	for attempt := 0; attempt < 20; attempt++ {
		resp, _, exchangeErr = c.Exchange(req, ln.Addr().String())
		if exchangeErr == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if exchangeErr != nil {
		t.Fatalf("DoT exchange: %v", exchangeErr)
	}
	if len(resp.Answer) != 1 {
		t.Fatalf("answers = %d, want 1", len(resp.Answer))
	}
}

// T013: a client that verifies the certificate must refuse one it does not
// trust. A listener that answered anyway would give an operator the impression
// that the channel is authenticated when it is not.
func TestDoTRejectsAnUntrustedCertificate(t *testing.T) {
	certFile, keyFile, _ := writeTestKeyPair(t, "dot-test")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	// The same wrap production applies: the library does not wrap a supplied
	// listener in TLS itself.
	tlsCfg := mustLoadTLS(t, certFile, keyFile)
	srv := &dns.Server{
		Listener:  tls.NewListener(ln, tlsCfg),
		Net:       "tcp-tls",
		TLSConfig: tlsCfg,
		Handler:   dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) { _ = w.WriteMsg(new(dns.Msg)) }),
	}
	go func() { _ = srv.ActivateAndServe() }()
	defer func() { _ = srv.Shutdown() }()
	time.Sleep(200 * time.Millisecond)

	// An empty pool trusts nothing, so the handshake must fail.
	c := &dns.Client{
		Net:       "tcp-tls",
		TLSConfig: &tls.Config{RootCAs: x509.NewCertPool(), ServerName: "localhost", MinVersion: tls.VersionTLS12},
		Timeout:   3 * time.Second,
	}
	req := new(dns.Msg)
	req.SetQuestion("dot.example.", dns.TypeA)
	if _, _, err := c.Exchange(req, ln.Addr().String()); err == nil {
		t.Fatal("a client with no trust anchor completed the handshake")
	}

	// And a name the certificate does not cover is refused too.
	c2 := &dns.Client{
		Net:       "tcp-tls",
		TLSConfig: &tls.Config{RootCAs: mustPool(t, certFile), ServerName: "wrong.example", MinVersion: tls.VersionTLS12},
		Timeout:   3 * time.Second,
	}
	if _, _, err := c2.Exchange(req, ln.Addr().String()); err == nil {
		t.Fatal("a client accepted a certificate for the wrong name")
	}
}

func mustLoadTLS(t *testing.T, certFile, keyFile string) *tls.Config {
	t.Helper()
	cfg, err := loadTLSConfig(certFile, keyFile)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func mustPool(t *testing.T, certFile string) *x509.CertPool {
	t.Helper()
	raw, err := os.ReadFile(certFile)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(raw) {
		t.Fatal("could not build a pool from the certificate")
	}
	return pool
}

// T013: DoH must complete a real HTTPS handshake and answer a real query. The
// listener goes through http.Server.ServeTLS, which wraps it, so this proves
// the path is encrypted rather than a plain HTTP endpoint on a TLS port.
func TestDoHCompletesARealHandshakeAndAnswers(t *testing.T) {
	certFile, keyFile, pool := writeTestKeyPair(t, "doh-test")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	srv := NewDoHServer(ln.Addr().String(), mustLoadTLS(t, certFile, keyFile),
		dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
			resp := new(dns.Msg)
			resp.SetReply(r)
			if len(r.Question) > 0 {
				resp.Answer = []dns.RR{&dns.A{
					Hdr: dns.RR_Header{Name: r.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60},
					A:   net.ParseIP("192.0.2.20"),
				}}
			}
			_ = w.WriteMsg(resp)
		}))
	go func() { _ = srv.ServeTLS(ln) }()
	time.Sleep(300 * time.Millisecond)

	// A client that verifies the certificate must reach the endpoint.
	c := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: "localhost", MinVersion: tls.VersionTLS12},
		},
		Timeout: 5 * time.Second,
	}
	req := new(dns.Msg)
	req.SetQuestion("doh.example.", dns.TypeA)
	raw, err := req.Pack()
	if err != nil {
		t.Fatal(err)
	}
	url := "https://" + ln.Addr().String() + "/dns-query"
	httpReq, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	httpReq.Header.Set("Content-Type", "application/dns-message")
	resp, err := c.Do(httpReq)
	if err != nil {
		t.Fatalf("DoH request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	out := new(dns.Msg)
	if err := out.Unpack(body); err != nil {
		t.Fatalf("unpack DoH answer: %v", err)
	}
	if len(out.Answer) != 1 {
		t.Fatalf("answers = %d, want 1", len(out.Answer))
	}

	// And a client with no trust anchor must be refused.
	strict := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: x509.NewCertPool(), ServerName: "localhost", MinVersion: tls.VersionTLS12},
		},
		Timeout: 5 * time.Second,
	}
	if _, err := strict.Do(httpReq.Clone(context.Background())); err == nil {
		t.Fatal("a client with no trust anchor completed the DoH handshake")
	}
}
