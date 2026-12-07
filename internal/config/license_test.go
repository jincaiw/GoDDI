package config

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"strings"
	"testing"
)

// A malformed public key must be refused at startup. Accepting it would make
// every licence verify as invalid, which reads as "no valid licence" rather than
// "the configuration is wrong" -- the harder failure to diagnose.
func TestLicensePublicKeyIsValidated(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	good := base64.StdEncoding.EncodeToString(pub)

	if err := (LicenseConfig{PublicKey: good}).Validate(); err != nil {
		t.Fatalf("a valid key was refused: %v", err)
	}
	if err := (LicenseConfig{}).Validate(); err != nil {
		t.Fatalf("an empty key disables enforcement and must be allowed: %v", err)
	}
	for _, bad := range []string{"not-base64!!", base64.StdEncoding.EncodeToString([]byte("short"))} {
		if err := (LicenseConfig{PublicKey: bad}).Validate(); err == nil {
			t.Fatalf("key %q was accepted", bad)
		}
	}
}

// Enforcement is off unless a key is configured, so a build that does not ship
// licences keeps working.
func TestLicenseIsDisabledWithoutAKey(t *testing.T) {
	if (LicenseConfig{}).Enabled() {
		t.Fatal("an empty key must not enable enforcement")
	}
	if !(LicenseConfig{PublicKey: base64.StdEncoding.EncodeToString(make([]byte, ed25519.PublicKeySize))}).Enabled() {
		t.Fatal("a configured key must enable enforcement")
	}
}

// The default tolerance absorbs an NTP correction; a configured one wins.
func TestLicenseClockToleranceDefault(t *testing.T) {
	if got := (LicenseConfig{}).Tolerance(); got != 3600 {
		t.Fatalf("default tolerance = %d, want 3600", got)
	}
	if got := (LicenseConfig{ClockToleranceSeconds: 60}).Tolerance(); got != 60 {
		t.Fatalf("configured tolerance = %d, want 60", got)
	}
	if err := (LicenseConfig{ClockToleranceSeconds: -1}).Validate(); err == nil ||
		!strings.Contains(err.Error(), "clock_tolerance_seconds") {
		t.Fatalf("a negative tolerance must be refused, got %v", err)
	}
}
