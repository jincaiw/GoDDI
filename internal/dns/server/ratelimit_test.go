package server

import (
	"testing"
	"time"

	"github.com/miekg/dns"
)

// The DNS listener's DoS protection had no test at all. A limiter that is
// silently disabled, or that keys every client together, is worse than none: it
// looks like protection while either letting a flood through or cutting off the
// wrong clients.

func TestADisabledClientLimitAllowsEverything(t *testing.T) {
	rl := NewRateLimiter(0, 0, 0)
	for i := 0; i < 1000; i++ {
		if !rl.AllowQuery("192.0.2.1") {
			t.Fatalf("query %d refused with the limiter disabled", i)
		}
	}
	if got := rl.ExceededCount(); got != 0 {
		t.Fatalf("exceeded count = %d with the limiter disabled", got)
	}
}

func TestTheBurstIsSpentThenRefused(t *testing.T) {
	rl := NewRateLimiter(1, 3, 0) // capacity 3
	for i := 0; i < 3; i++ {
		if !rl.AllowQuery("198.51.100.7") {
			t.Fatalf("query %d refused inside the burst", i)
		}
	}
	if rl.AllowQuery("198.51.100.7") {
		t.Fatal("the burst was exceeded and the query was still allowed")
	}
	if got := rl.ExceededCount(); got != 1 {
		t.Fatalf("exceeded count = %d, want 1", got)
	}
}

// One noisy client must not silence the others. Keying every client together is
// the failure mode where an attacker denies service to everybody by being loud.
func TestOneClientExhaustingItsBucketDoesNotAffectAnother(t *testing.T) {
	rl := NewRateLimiter(1, 2, 0)
	for i := 0; i < 2; i++ {
		rl.AllowQuery("203.0.113.9")
	}
	if rl.AllowQuery("203.0.113.9") {
		t.Fatal("the noisy client was not limited")
	}
	if !rl.AllowQuery("203.0.113.10") {
		t.Fatal("an unrelated client was refused because another was noisy")
	}
}

// Tokens refill over time and never exceed the burst, so a client that goes
// quiet for a long while cannot bank an unbounded burst.
func TestTokensRefillAndStayCappedAtTheBurst(t *testing.T) {
	rl := NewRateLimiter(10, 5, 0)
	const ip = "192.0.2.50"
	rl.AllowQuery(ip) // create the bucket

	rl.mu.Lock()
	b := rl.buckets[ip]
	b.tokens = 0
	b.last = time.Now().Add(-time.Hour) // a long quiet period
	rl.mu.Unlock()

	// A full hour of refill must leave exactly the burst, not a huge number.
	if !rl.AllowQuery(ip) {
		t.Fatal("a refilled bucket refused a query")
	}
	rl.mu.Lock()
	remaining := rl.buckets[ip].tokens
	rl.mu.Unlock()
	if remaining > float64(rl.clientBurst) {
		t.Fatalf("tokens = %v exceeded the burst %d", remaining, rl.clientBurst)
	}
}

func TestResponseRateLimitIsDisabledAtZero(t *testing.T) {
	rl := NewRateLimiter(0, 0, 0)
	for i := 0; i < 100; i++ {
		if !rl.AllowResponse("q/a/0/1/1") {
			t.Fatalf("response %d withheld with RRL disabled", i)
		}
	}
}

// Above the threshold, every second identical response is withheld (slip=2):
// a legitimate client retries over TCP while a reflection flood is blunted. The
// first `threshold` responses are always allowed.
func TestResponseRateLimitWithholdsEverySecondAboveTheThreshold(t *testing.T) {
	rl := NewRateLimiter(0, 0, 3)
	const key = "flood.example./A/NOERROR/1/1"

	for i := 0; i < 3; i++ {
		if !rl.AllowResponse(key) {
			t.Fatalf("response %d inside the threshold was withheld", i)
		}
	}
	// Count 4 is above the threshold: slip becomes 1, 1%2 != 0 -> withheld.
	if rl.AllowResponse(key) {
		t.Fatal("the first response above the threshold was allowed")
	}
	// Count 5: slip 2 -> allowed.
	if !rl.AllowResponse(key) {
		t.Fatal("the second response above the threshold should slip through")
	}
	// Count 6: slip 3 -> withheld.
	if rl.AllowResponse(key) {
		t.Fatal("the third response above the threshold should be withheld")
	}
}

// A different answer must not share the flood bucket, or one hot name would
// throttle every other name. Two keys that differ in name, in answer count or in
// the first answer type must all be distinct.
func TestResponseKeyDistinguishesAnswers(t *testing.T) {
	mk := func(name string, answers int, rrtype uint16) *dns.Msg {
		m := new(dns.Msg)
		m.SetQuestion(name, dns.TypeA)
		for i := 0; i < answers; i++ {
			if rrtype == dns.TypeAAAA {
				m.Answer = append(m.Answer, &dns.AAAA{Hdr: dns.RR_Header{Name: name, Rrtype: dns.TypeAAAA, Class: dns.ClassINET}})
			} else {
				m.Answer = append(m.Answer, &dns.A{Hdr: dns.RR_Header{Name: name, Rrtype: dns.TypeA, Class: dns.ClassINET}})
			}
		}
		return m
	}

	base := ResponseKey("one.example.", dns.TypeA, mk("one.example.", 1, dns.TypeA))
	otherName := ResponseKey("two.example.", dns.TypeA, mk("two.example.", 1, dns.TypeA))
	otherCount := ResponseKey("one.example.", dns.TypeA, mk("one.example.", 2, dns.TypeA))
	otherType := ResponseKey("one.example.", dns.TypeA, mk("one.example.", 1, dns.TypeAAAA))

	for label, k := range map[string]string{"name": otherName, "count": otherCount, "type": otherType} {
		if k == base {
			t.Fatalf("two answers differing in %s produced the same RRL key %q", label, k)
		}
	}

	// Case-insensitive on the name: DNS names compare case-insensitively, and
	// a flood that varies case must not get a fresh bucket each time.
	upper := ResponseKey("ONE.EXAMPLE.", dns.TypeA, mk("ONE.EXAMPLE.", 1, dns.TypeA))
	if upper != base {
		t.Fatalf("case variation produced a different bucket: %q vs %q", upper, base)
	}
}

// Idle buckets and expired RRL windows are swept so a flood of unique sources
// cannot grow memory without bound.
func TestTheSweepDropsIdleState(t *testing.T) {
	rl := NewRateLimiter(10, 5, 10)
	rl.AllowQuery("192.0.2.30")
	rl.AllowResponse("hot.example./A/NOERROR/1/1")

	rl.mu.Lock()
	rl.buckets["192.0.2.30"].last = time.Now().Add(-time.Hour)
	rl.lastSweep = time.Now().Add(-time.Hour)
	for k, w := range rl.rrlCounts {
		w.window = time.Now().Unix() - 100
		_ = k
	}
	rl.mu.Unlock()

	// Any query triggers a sweep.
	rl.AllowQuery("192.0.2.31")

	rl.mu.Lock()
	defer rl.mu.Unlock()
	if _, ok := rl.buckets["192.0.2.30"]; ok {
		t.Error("an idle bucket survived the sweep")
	}
	if _, ok := rl.rrlCounts["hot.example./A/NOERROR/1/1"]; ok {
		t.Error("an expired RRL window survived the sweep")
	}
}

// The zone suffix on an IPv6 literal must not create a second bucket for the
// same address.
func TestNormaliseClientIPStripsTheZone(t *testing.T) {
	if got := normalizeClientIP("fe80::1%en0"); got != "fe80::1" {
		t.Fatalf("normaliseClientIP = %q, want the zone stripped", got)
	}
	// A non-IP (should not happen on the request path, but must not panic).
	if got := normalizeClientIP("not-an-ip"); got != "not-an-ip" {
		t.Fatalf("normaliseClientIP = %q", got)
	}
}
