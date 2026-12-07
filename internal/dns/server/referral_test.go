package server

import (
	"path/filepath"
	"testing"

	"github.com/jincaiw/GoDDI/internal/config"
	"github.com/jincaiw/GoDDI/internal/dataplane"
	"github.com/jincaiw/GoDDI/internal/dns/cache"
	"github.com/jincaiw/GoDDI/internal/dns/filter"
	"github.com/jincaiw/GoDDI/internal/dns/forwarder"
	"github.com/jincaiw/GoDDI/internal/dns/zone"
	"github.com/miekg/dns"
)

// R6-001: a name below a child NS must produce a referral with legal glue,
// never this zone's NXDOMAIN. An NXDOMAIN here would tell a resolver the child
// zone does not exist, and the resolver would stop walking and never reach the
// real servers.
func TestADelegatedNameReturnsAReferralWithGlue(t *testing.T) {
	store, err := dataplane.Open(config.DataPlaneZone, filepath.Join(t.TempDir(), "zones.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	zs := zone.NewStore(store.DB)
	defer zs.Close()
	zm := zone.NewZoneManager(store.DB, zs)
	z, err := zm.CreateZone(zone.ZoneOptions{Name: "example.test", Type: string(zone.ZoneTypePrimary)})
	if err != nil {
		t.Fatal(err)
	}
	rm := zone.NewRecordManager(store.DB, zs, zm)
	for _, rec := range []zone.RecordOptions{
		{Name: "child", Type: "NS", Value: "ns1.child.example.test."},
		{Name: "ns1.child", Type: "A", Value: "192.0.2.53"},
		{Name: "www", Type: "A", Value: "192.0.2.10"},
	} {
		if _, err := rm.CreateRecord(z.ID, rec); err != nil {
			t.Fatalf("create %s %s: %v", rec.Name, rec.Type, err)
		}
	}
	zs.Load()

	cfg := &config.Config{}
	cfg.DNS.Recursion.Enabled = false
	srv := New(cfg, cache.New(cache.Config{MaxEntries: 16}), filter.NewFilterEngine(false),
		forwarder.NewForwarderGroup(forwarder.StrategySequential, 0), nil, nil, zs)

	resp, denied, found := srv.lookupAuthoritative("host.child.example.test.", dns.TypeA, "192.0.2.1", false)
	if denied || !found || resp == nil {
		t.Fatalf("referral lookup = (denied=%v, found=%v)", denied, found)
	}
	if resp.Rcode == dns.RcodeNameError {
		t.Fatal("a delegated name was answered with this zone's NXDOMAIN")
	}
	if resp.Authoritative {
		t.Fatal("a referral was marked authoritative; a resolver would cache it as this zone's data")
	}
	var nsCount, glueCount int
	for _, rr := range resp.Ns {
		if _, ok := rr.(*dns.NS); ok {
			nsCount++
		}
	}
	for _, rr := range resp.Extra {
		switch rr.(type) {
		case *dns.A, *dns.AAAA:
			glueCount++
		}
	}
	if nsCount == 0 {
		t.Fatal("the referral carried no NS records")
	}
	if glueCount == 0 {
		t.Fatal("the referral carried no glue")
	}
	if len(resp.Answer) != 0 {
		t.Fatalf("the referral answered %d records; a referral answers none", len(resp.Answer))
	}
}

// A name this zone does own is still answered authoritatively, so the
// delegation check cannot be passing by referring everything.
func TestAnOwnedNameIsStillAnsweredAuthoritatively(t *testing.T) {
	store, err := dataplane.Open(config.DataPlaneZone, filepath.Join(t.TempDir(), "zones.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	zs := zone.NewStore(store.DB)
	defer zs.Close()
	zm := zone.NewZoneManager(store.DB, zs)
	z, err := zm.CreateZone(zone.ZoneOptions{Name: "example.test", Type: string(zone.ZoneTypePrimary)})
	if err != nil {
		t.Fatal(err)
	}
	rm := zone.NewRecordManager(store.DB, zs, zm)
	for _, rec := range []zone.RecordOptions{
		{Name: "child", Type: "NS", Value: "ns1.child.example.test."},
		{Name: "www", Type: "A", Value: "192.0.2.10"},
	} {
		if _, err := rm.CreateRecord(z.ID, rec); err != nil {
			t.Fatal(err)
		}
	}
	zs.Load()

	cfg := &config.Config{}
	cfg.DNS.Recursion.Enabled = false
	srv := New(cfg, cache.New(cache.Config{MaxEntries: 16}), filter.NewFilterEngine(false),
		forwarder.NewForwarderGroup(forwarder.StrategySequential, 0), nil, nil, zs)

	resp, _, found := srv.lookupAuthoritative("www.example.test.", dns.TypeA, "192.0.2.1", false)
	if !found || resp == nil {
		t.Fatal("an owned name got no authoritative answer")
	}
	if !resp.Authoritative {
		t.Fatal("an owned name was not marked authoritative")
	}
	if len(resp.Answer) == 0 {
		t.Fatal("an owned name was answered with no records")
	}
}
