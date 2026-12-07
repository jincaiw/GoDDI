package license

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func testKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

func claims(expires time.Time, graceDays int) Claims {
	return Claims{
		LicenseID: "lic-1",
		Customer:  "Example Org",
		Product:   Product,
		Edition:   "enterprise",
		IssuedAt:  expires.AddDate(-1, 0, 0).UTC().Format(time.RFC3339),
		ExpiresAt: expires.UTC().Format(time.RFC3339),
		GraceDays: graceDays,
		Nodes:     3,
	}
}

func signed(t *testing.T, priv ed25519.PrivateKey, c Claims) []byte {
	t.Helper()
	doc, err := Sign(priv, c)
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

func verifierAt(t *testing.T, pub ed25519.PublicKey, now time.Time) *Verifier {
	t.Helper()
	v, err := NewVerifier(pub)
	if err != nil {
		t.Fatal(err)
	}
	v.SetClock(func() time.Time { return now })
	return v
}

// A licence signed by the vendor key verifies and reads as valid before expiry.
func TestSignedLicenseVerifies(t *testing.T) {
	pub, priv := testKey(t)
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	c := claims(now.AddDate(0, 1, 0), 30)
	got, err := verifierAt(t, pub, now).Verify(signed(t, priv, c))
	if err != nil {
		t.Fatalf("a correctly signed licence must verify: %v", err)
	}
	if got.Customer != "Example Org" || got.LicenseID != "lic-1" {
		t.Fatalf("claims round trip lost data: %+v", got)
	}
}

// Editing the claims after signing must fail: that is the whole point of the
// signature.
func TestTamperedClaimsAreRejected(t *testing.T) {
	pub, priv := testKey(t)
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	doc := signed(t, priv, claims(now.AddDate(0, 1, 0), 30))

	var parsed Document
	if err := json.Unmarshal(doc, &parsed); err != nil {
		t.Fatal(err)
	}
	// Push the expiry out by a year, keeping the original signature.
	parsed.Claims.ExpiresAt = now.AddDate(1, 1, 0).UTC().Format(time.RFC3339)
	tampered, err := json.Marshal(parsed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := verifierAt(t, pub, now).Verify(tampered); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("an extended expiry must fail verification, got %v", err)
	}
}

// A licence signed by a different key is not accepted.
func TestLicenseFromAnotherKeyIsRejected(t *testing.T) {
	pub, _ := testKey(t)
	_, otherPriv := testKey(t)
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	doc := signed(t, otherPriv, claims(now.AddDate(0, 1, 0), 30))
	if _, err := verifierAt(t, pub, now).Verify(doc); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("a foreign signature must be rejected, got %v", err)
	}
}

// A licence for another product is refused rather than half-applied.
func TestWrongProductIsRejected(t *testing.T) {
	pub, priv := testKey(t)
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	c := claims(now.AddDate(0, 1, 0), 30)
	c.Product = "SomethingElse"
	if _, err := verifierAt(t, pub, now).Verify(signed(t, priv, c)); !errors.Is(err, ErrWrongProduct) {
		t.Fatalf("a foreign product must be rejected, got %v", err)
	}
}

// The status progression is the enforcement contract: valid, then grace, then
// expired, with the boundaries where the ADR-style policy says they are.
func TestStatusProgressesThroughGraceToExpired(t *testing.T) {
	pub, priv := testKey(t)
	expires := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	c := claims(expires, 30)
	doc := signed(t, priv, c)

	for _, tc := range []struct {
		name string
		at   time.Time
		want Status
	}{
		{"before expiry", expires.Add(-time.Hour), StatusValid},
		{"exactly at expiry", expires, StatusGrace},
		{"inside grace", expires.AddDate(0, 0, 29), StatusGrace},
		{"grace ends", expires.AddDate(0, 0, 30), StatusExpired},
		{"well after", expires.AddDate(0, 1, 0), StatusExpired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := verifierAt(t, pub, tc.at)
			got, err := v.Verify(doc)
			if err != nil {
				t.Fatal(err)
			}
			if status := v.Evaluate(got); status != tc.want {
				t.Fatalf("status at %s = %s, want %s", tc.at.Format(time.RFC3339), status, tc.want)
			}
		})
	}
}

// The enforcement decision is what protects the network: expiry stops writes,
// never the data plane. This test pins the policy in one place so a later change
// has to argue with it explicitly.
func TestExpiryBlocksWritesOnly(t *testing.T) {
	for _, tc := range []struct {
		status Status
		writes bool
	}{
		{StatusValid, true},
		{StatusGrace, true},
		{StatusExpired, false},
		{StatusInvalid, false},
		{StatusUnlicensed, true},
	} {
		if got := Enforce(tc.status).AllowWrites; got != tc.writes {
			t.Fatalf("Enforce(%s).AllowWrites = %t, want %t", tc.status, got, tc.writes)
		}
	}
	// An expired licence must say what still works, or an operator will assume
	// the product is down when it is not.
	reason := Enforce(StatusExpired).Reason
	if !strings.Contains(reason, "DHCP") || !strings.Contains(reason, "DNS") {
		t.Fatalf("the expiry reason must say the data plane keeps serving, got %q", reason)
	}
}

// A negative grace period is a malformed licence, not a zero-grace one.
func TestNegativeGraceIsMalformed(t *testing.T) {
	pub, priv := testKey(t)
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	c := claims(now.AddDate(0, 1, 0), -1)
	if _, err := verifierAt(t, pub, now).Verify(signed(t, priv, c)); !errors.Is(err, ErrMalformed) {
		t.Fatalf("a negative grace period must be rejected, got %v", err)
	}
}

// A short public key is refused at construction so a misconfiguration cannot
// silently invalidate every licence.
func TestShortPublicKeyIsRefused(t *testing.T) {
	if _, err := NewVerifier(ed25519.PublicKey("short")); err == nil {
		t.Fatal("a short public key was accepted")
	}
}

// Garbage documents fail as malformed rather than as a signature failure, so the
// operator sees "the file is wrong" and not "the vendor key is wrong".
func TestMalformedDocumentIsReported(t *testing.T) {
	pub, _ := testKey(t)
	v, err := NewVerifier(pub)
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{"", "not json", `{"claims":{},"signature":"!!!"}`, `{"claims":{},"signature":"` + base64.StdEncoding.EncodeToString([]byte("short")) + `"}`} {
		if _, err := v.Verify([]byte(body)); !errors.Is(err, ErrMalformed) {
			t.Fatalf("body %q gave %v, want ErrMalformed", body, err)
		}
	}
}

// Rolling the clock back after the installation has seen a later date is
// detected; an NTP-sized correction is not.
func TestClockGuardDetectsRollbackBeyondTolerance(t *testing.T) {
	g := &ClockGuard{}
	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	if g.Observe(base, time.Hour) {
		t.Fatal("the first observation cannot be a rollback")
	}
	// A small correction forward is normal.
	if g.Observe(base.Add(30*time.Minute), time.Hour) {
		t.Fatal("a forward correction was reported as a rollback")
	}
	// A small correction backward within tolerance is normal too.
	if g.Observe(base.Add(30*time.Minute-time.Minute), time.Hour) {
		t.Fatal("an NTP-sized correction was reported as a rollback")
	}
	// A year back is not.
	if !g.Observe(base.AddDate(-1, 0, 0), time.Hour) {
		t.Fatal("a one-year rollback was not detected")
	}
}

// Remaining time is zero once expired and never negative.
func TestRemainingIsNeverNegative(t *testing.T) {
	pub, _ := testKey(t)
	expires := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	c := claims(expires, 0)
	v := verifierAt(t, pub, expires.AddDate(0, 1, 0))
	if got := v.Remaining(c); got != 0 {
		t.Fatalf("remaining after expiry = %v, want 0", got)
	}
	v = verifierAt(t, pub, expires.Add(-48*time.Hour))
	if got := v.Remaining(c); got != 48*time.Hour {
		t.Fatalf("remaining before expiry = %v, want 48h", got)
	}
}
