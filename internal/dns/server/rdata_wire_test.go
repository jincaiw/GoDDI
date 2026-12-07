package server

import (
	"net"
	"testing"

	"github.com/jincaiw/GoDDI/internal/config"
	"github.com/miekg/dns"
)

// seedWireRecords puts one record of each type into the test zone.
func seedWireRecords(t *testing.T) *Server {
	t.Helper()
	zs, db := newTestZoneStoreWithDB(t, "primary", nil)
	// Records are stored fully qualified: the store keys on the FQDN, and a
	// relative name would silently never be found.
	// The preference, weight and port live in their own columns; value holds
	// only the target. Storing the whole presentation form in value would
	// produce a record with a zero preference, which is what a mail server
	// silently stops being reached by.
	rows := []struct {
		name, rtype, value     string
		priority, weight, port int
	}{
		{"www.example.test.", "A", "192.0.2.10", 0, 0, 0},
		{"www.example.test.", "AAAA", "2001:db8::10", 0, 0, 0},
		{"mail.example.test.", "MX", "mail.example.test.", 10, 0, 0},
		{"alias.example.test.", "CNAME", "www.example.test.", 0, 0, 0},
		{"_sip._tcp.example.test.", "SRV", "sip.example.test.", 10, 60, 5060},
		{"txt.example.test.", "TXT", "v=spf1 -all", 0, 0, 0},
	}
	for _, r := range rows {
		if _, err := db.Exec(`
			INSERT INTO dns_records (id, zone_id, name, type, value, ttl, enabled, owner,
				priority, weight, port, authored_locally)
			VALUES (?, 'z1', ?, ?, ?, 300, 1, 'api', ?, ?, ?, 0)`,
			"rec-"+r.name+"-"+r.rtype, r.name, r.rtype, r.value,
			r.priority, r.weight, r.port); err != nil {
			t.Fatalf("seed %s %s: %v", r.name, r.rtype, err)
		}
	}
	// An NS RRset at a child, which is a delegation point rather than data.
	if _, err := db.Exec(`
		INSERT INTO dns_records (id, zone_id, name, type, value, ttl, enabled, owner, authored_locally)
		VALUES ('rec-ns', 'z1', 'sub.example.test.', 'NS', 'ns1.sub.example.test.', 300, 1, 'api', 0)`); err != nil {
		t.Fatal(err)
	}
	// A reverse zone of its own: a PTR lives in in-addr.arpa, not in the
	// forward zone, so querying it through example.test. would correctly find
	// nothing.
	if _, err := db.Exec(`
		INSERT INTO dns_zones (id, name, type, enabled, default_ttl, soa_mname, soa_rname,
			serial, refresh, retry, expire, minimum)
		VALUES ('z2', '2.0.192.in-addr.arpa.', 'primary', 1, 300, 'ns1.example.test.',
			'admin.example.test.', 1, 3600, 600, 86400, 300)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		INSERT INTO dns_records (id, zone_id, name, type, value, ttl, enabled, owner, authored_locally)
		VALUES ('rec-ptr', 'z2', '10.2.0.192.in-addr.arpa.', 'PTR', 'www.example.test.', 300, 1, 'api', 0)`); err != nil {
		t.Fatal(err)
	}
	zs.Load()
	return New(&config.Config{}, nil, nil, nil, nil, nil, zs)
}

// T006: the RDATA a client receives must be the RDATA that was stored. Asserting
// only that "an answer exists" would pass even if the encoder emitted the wrong
// address or mangled a preference, which is how a mail server silently stops
// receiving.
func TestTheWireCarriesTheStoredRdataForEveryType(t *testing.T) {
	srv := seedWireRecords(t)

	for _, tc := range []struct {
		qname string
		qtype uint16
		check func(*testing.T, dns.RR)
	}{
		{"www.example.test.", dns.TypeA, func(t *testing.T, rr dns.RR) {
			a, ok := rr.(*dns.A)
			if !ok || !a.A.Equal(net.ParseIP("192.0.2.10")) {
				t.Fatalf("A rdata = %v", rr)
			}
		}},
		{"www.example.test.", dns.TypeAAAA, func(t *testing.T, rr dns.RR) {
			a, ok := rr.(*dns.AAAA)
			if !ok || !a.AAAA.Equal(net.ParseIP("2001:db8::10")) {
				t.Fatalf("AAAA rdata = %v", rr)
			}
		}},
		{"mail.example.test.", dns.TypeMX, func(t *testing.T, rr dns.RR) {
			m, ok := rr.(*dns.MX)
			if !ok || m.Preference != 10 || m.Mx != "mail.example.test." {
				t.Fatalf("MX rdata = %v", rr)
			}
		}},
		{"alias.example.test.", dns.TypeCNAME, func(t *testing.T, rr dns.RR) {
			c, ok := rr.(*dns.CNAME)
			if !ok || c.Target != "www.example.test." {
				t.Fatalf("CNAME rdata = %v", rr)
			}
		}},
		{"_sip._tcp.example.test.", dns.TypeSRV, func(t *testing.T, rr dns.RR) {
			s, ok := rr.(*dns.SRV)
			if !ok || s.Priority != 10 || s.Weight != 60 || s.Port != 5060 ||
				s.Target != "sip.example.test." {
				t.Fatalf("SRV rdata = %v", rr)
			}
		}},
		{"txt.example.test.", dns.TypeTXT, func(t *testing.T, rr dns.RR) {
			x, ok := rr.(*dns.TXT)
			if !ok || len(x.Txt) != 1 || x.Txt[0] != "v=spf1 -all" {
				t.Fatalf("TXT rdata = %v", rr)
			}
		}},
		{"10.2.0.192.in-addr.arpa.", dns.TypePTR, func(t *testing.T, rr dns.RR) {
			x, ok := rr.(*dns.PTR)
			if !ok || x.Ptr != "www.example.test." {
				t.Fatalf("PTR rdata = %v", rr)
			}
		}},
	} {
		t.Run(dns.TypeToString[tc.qtype], func(t *testing.T) {
			resp, denied, found := srv.lookupAuthoritative(tc.qname, tc.qtype, "192.0.2.1", false)
			if denied || !found || resp == nil {
				t.Fatalf("lookup = (denied=%v, found=%v)", denied, found)
			}
			if len(resp.Answer) == 0 {
				t.Fatal("no answer records")
			}
			// The answer must survive a real pack/unpack round trip: that is
			// what a client actually receives.
			raw, err := resp.Pack()
			if err != nil {
				t.Fatalf("pack: %v", err)
			}
			out := new(dns.Msg)
			if err := out.Unpack(raw); err != nil {
				t.Fatalf("unpack: %v", err)
			}
			tc.check(t, out.Answer[0])
		})
	}
}

// T006: the SOA is what a resolver uses to cache a negative answer and to
// decide when to refresh, so its fields have to arrive intact.
func TestTheSOAArrivesIntact(t *testing.T) {
	srv := seedWireRecords(t)
	resp, _, found := srv.lookupAuthoritative("example.test.", dns.TypeSOA, "192.0.2.1", false)
	if !found || resp == nil || len(resp.Answer) == 0 {
		t.Fatal("no SOA answer")
	}
	raw, err := resp.Pack()
	if err != nil {
		t.Fatal(err)
	}
	out := new(dns.Msg)
	if err := out.Unpack(raw); err != nil {
		t.Fatal(err)
	}
	soa, ok := out.Answer[0].(*dns.SOA)
	if !ok {
		t.Fatalf("answer = %T, want SOA", out.Answer[0])
	}
	if soa.Ns != "ns1.example.test." || soa.Mbox != "admin.example.test." {
		t.Fatalf("SOA names = %q %q", soa.Ns, soa.Mbox)
	}
	if soa.Refresh != 3600 || soa.Retry != 600 || soa.Expire != 86400 || soa.Minttl != 300 {
		t.Fatalf("SOA timers = %d/%d/%d/%d", soa.Refresh, soa.Retry, soa.Expire, soa.Minttl)
	}
}

// T006: an NS at a delegation point is a referral, and the glue has to travel
// with it or a resolver cannot reach the child.
func TestTheDelegationNSArrivesWithItsGlue(t *testing.T) {
	srv := seedWireRecords(t)
	resp, _, found := srv.lookupAuthoritative("host.sub.example.test.", dns.TypeA, "192.0.2.1", false)
	if !found || resp == nil {
		t.Fatal("no referral")
	}
	if resp.Authoritative {
		t.Fatal("a referral was marked authoritative")
	}
	var ns int
	for _, rr := range resp.Ns {
		if _, ok := rr.(*dns.NS); ok {
			ns++
		}
	}
	if ns == 0 {
		t.Fatalf("authority carried no NS: %v", resp.Ns)
	}
}

// T010/T107: a negative answer must carry the SOA so a resolver can cache it
// for the right time, and NODATA must be distinguishable from NXDOMAIN.
func TestNegativeAnswersCarryTheSOAAndKeepTheirRcode(t *testing.T) {
	srv := seedWireRecords(t)

	nx, _, found := srv.lookupAuthoritative("missing.example.test.", dns.TypeA, "192.0.2.1", false)
	if !found || nx == nil {
		t.Fatal("no NXDOMAIN answer")
	}
	if nx.Rcode != dns.RcodeNameError {
		t.Fatalf("rcode = %s, want NXDOMAIN", dns.RcodeToString[nx.Rcode])
	}
	var soa *dns.SOA
	for _, rr := range nx.Ns {
		if s, ok := rr.(*dns.SOA); ok {
			soa = s
		}
	}
	if soa == nil {
		t.Fatal("the NXDOMAIN carried no SOA, so a resolver cannot cache it")
	}

	// An existing name asked for a type it does not have is NODATA: NOERROR
	// with an SOA, not NXDOMAIN. Getting this wrong makes a resolver cache
	// "this name does not exist" for a name that does.
	nodata, _, found2 := srv.lookupAuthoritative("www.example.test.", dns.TypeMX, "192.0.2.1", false)
	if !found2 || nodata == nil {
		t.Fatal("no NODATA answer")
	}
	if nodata.Rcode != dns.RcodeSuccess {
		t.Fatalf("NODATA rcode = %s, want NOERROR", dns.RcodeToString[nodata.Rcode])
	}
	if len(nodata.Answer) != 0 {
		t.Fatalf("NODATA carried %d answers", len(nodata.Answer))
	}
}
