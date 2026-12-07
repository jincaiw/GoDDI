// Package license implements offline licence verification for GoDDI.
//
// The recommended enforcement model, and the reason it is this shape:
//
// A DDI product sits in front of a network. If a licence lapses and the product
// stops answering DHCP, every client on that network loses its address when the
// next lease expires. That is a far worse outcome than an unlicensed install, so
// expiry must never stop the data plane. What it does stop is the control plane:
// configuration writes, new resource creation and console changes. The
// deployment keeps serving the network it already serves, and stops changing.
//
// Concretely, after expiry (plus a grace period):
//
//   - DHCP and DNS keep serving existing configuration.
//   - Configuration writes are refused with a clear, actionable error.
//   - Reads, metrics and the health endpoints keep working, so an operator can
//     see why writes are refused.
//
// The licence itself is an Ed25519-signed JSON document verified against a
// public key compiled into the binary. No network call, no clock authority, no
// vendor service: a DDI deployment is often on an isolated network, and a
// licence check that needs the internet would fail exactly where the product is
// used.
//
// Clock trust is the honest limitation: the check uses the system clock, so a
// deliberately set-back clock can extend a licence. That is documented rather
// than hidden, and it is bounded by recording the newest time this installation
// has observed in its own database, so rolling the clock back after the fact is
// detected.
package license

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Status is the enforcement state derived from a licence and the clock.
type Status string

const (
	// StatusUnlicensed means no licence is installed. It is a valid state: a
	// fresh installation runs before anyone has pasted a key, and refusing to
	// start would make the product uninstallable.
	StatusUnlicensed Status = "unlicensed"
	// StatusValid means the licence is current.
	StatusValid Status = "valid"
	// StatusGrace means the licence has expired but the grace period has not.
	// Writes are still allowed so a renewal can be applied without an outage.
	StatusGrace Status = "grace"
	// StatusExpired means the licence and its grace period have both passed.
	// Control-plane writes are refused; the data plane keeps serving.
	StatusExpired Status = "expired"
	// StatusInvalid means the document could not be verified. It is treated as
	// expired for enforcement but reported distinctly, because "tampered" and
	// "lapsed" need different operator responses.
	StatusInvalid Status = "invalid"
)

// Claims is the signed content of a licence.
type Claims struct {
	// LicenseID identifies this licence, so two renewals can be told apart.
	LicenseID string `json:"license_id"`
	// Customer is the licensed organisation, shown in the console.
	Customer string `json:"customer"`
	// Product is the licensed product name. It must match the build's product.
	Product string `json:"product"`
	// Edition is informational; it is not enforced.
	Edition string `json:"edition"`
	// IssuedAt and ExpiresAt bound the licence. RFC3339 in UTC.
	IssuedAt  string `json:"issued_at"`
	ExpiresAt string `json:"expires_at"`
	// GraceDays is how long after ExpiresAt writes are still allowed.
	GraceDays int `json:"grace_days"`
	// Nodes is the licensed node count, for display. Not enforced in this
	// release: counting nodes reliably needs the coordinator, and a licence
	// that silently refuses a third node would be a surprise during an outage.
	Nodes int `json:"nodes"`
}

// Document is a claims set plus its signature.
type Document struct {
	Claims    Claims `json:"claims"`
	Signature string `json:"signature"`
}

// Product is the product name this build expects in a licence.
const Product = "GoDDI"

var (
	// ErrNoLicense means no licence is installed.
	ErrNoLicense = errors.New("license: no licence is installed")
	// ErrBadSignature means the document was not signed by the vendor key.
	ErrBadSignature = errors.New("license: signature does not verify")
	// ErrWrongProduct means the licence is for a different product.
	ErrWrongProduct = errors.New("license: licence is for a different product")
	// ErrMalformed means the document could not be parsed.
	ErrMalformed = errors.New("license: licence document is malformed")
)

// Verifier checks signed licence documents against one public key.
type Verifier struct {
	pub  ed25519.PublicKey
	now  func() time.Time
	prod string
}

// NewVerifier returns a verifier for the given public key.
//
// A nil or short key is refused at construction rather than accepted and failing
// every verification later: a misconfigured key must stop the build, not silently
// mark every licence invalid.
func NewVerifier(pub ed25519.PublicKey) (*Verifier, error) {
	if len(pub) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("license: public key must be %d bytes, got %d", ed25519.PublicKeySize, len(pub))
	}
	return &Verifier{pub: pub, now: time.Now, prod: Product}, nil
}

// SetClock replaces the clock. Tests use it; production does not.
func (v *Verifier) SetClock(now func() time.Time) { v.now = now }

// Verify parses and verifies a licence document and returns its claims.
//
// The signature covers the canonical JSON of the claims, so a document whose
// claims were edited after signing fails here even if it still parses.
func (v *Verifier) Verify(document []byte) (Claims, error) {
	var doc Document
	if err := json.Unmarshal(document, &doc); err != nil {
		return Claims{}, fmt.Errorf("%w: %v", ErrMalformed, err)
	}
	sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(doc.Signature))
	if err != nil {
		return Claims{}, fmt.Errorf("%w: signature is not base64: %v", ErrMalformed, err)
	}
	if len(sig) != ed25519.SignatureSize {
		return Claims{}, fmt.Errorf("%w: signature is %d bytes", ErrMalformed, len(sig))
	}
	payload, err := canonicalClaims(doc.Claims)
	if err != nil {
		return Claims{}, err
	}
	if !ed25519.Verify(v.pub, payload, sig) {
		return Claims{}, ErrBadSignature
	}
	if doc.Claims.Product != v.prod {
		return Claims{}, fmt.Errorf("%w: got %q, want %q", ErrWrongProduct, doc.Claims.Product, v.prod)
	}
	if _, err := time.Parse(time.RFC3339, doc.Claims.IssuedAt); err != nil {
		return Claims{}, fmt.Errorf("%w: issued_at: %v", ErrMalformed, err)
	}
	if _, err := time.Parse(time.RFC3339, doc.Claims.ExpiresAt); err != nil {
		return Claims{}, fmt.Errorf("%w: expires_at: %v", ErrMalformed, err)
	}
	if doc.Claims.GraceDays < 0 {
		return Claims{}, fmt.Errorf("%w: grace_days must not be negative", ErrMalformed)
	}
	return doc.Claims, nil
}

// canonicalClaims is the exact byte sequence that is signed. It is JSON of the
// struct in field order, which is stable for this type; it is not a general
// canonicalisation scheme.
func canonicalClaims(c Claims) ([]byte, error) {
	return json.Marshal(c)
}

// Sign produces a document for the given claims. It exists so tests and the
// vendor-side tooling use the same bytes the verifier checks.
func Sign(priv ed25519.PrivateKey, c Claims) ([]byte, error) {
	payload, err := canonicalClaims(c)
	if err != nil {
		return nil, err
	}
	sig := ed25519.Sign(priv, payload)
	doc := Document{Claims: c, Signature: base64.StdEncoding.EncodeToString(sig)}
	return json.MarshalIndent(doc, "", "  ")
}

// Evaluate turns verified claims into a status at the verifier's clock.
//
// The grace period is inclusive of its last day: a licence that expired at
// 2026-01-01T00:00:00Z with 30 grace days is in grace until
// 2026-01-31T00:00:00Z, and expired from that instant.
func (v *Verifier) Evaluate(c Claims) Status {
	expires, err := time.Parse(time.RFC3339, c.ExpiresAt)
	if err != nil {
		return StatusInvalid
	}
	now := v.now().UTC()
	if now.Before(expires) {
		return StatusValid
	}
	graceEnd := expires.AddDate(0, 0, c.GraceDays)
	if now.Before(graceEnd) {
		return StatusGrace
	}
	return StatusExpired
}

// Remaining returns how long the licence has left, or zero once it has expired.
func (v *Verifier) Remaining(c Claims) time.Duration {
	expires, err := time.Parse(time.RFC3339, c.ExpiresAt)
	if err != nil {
		return 0
	}
	d := expires.Sub(v.now().UTC())
	if d < 0 {
		return 0
	}
	return d
}

// Decision is the enforcement outcome for one request.
type Decision struct {
	Status Status
	// AllowWrites reports whether control-plane writes may proceed.
	AllowWrites bool
	// Reason is a short, operator-facing explanation.
	Reason string
}

// Enforce derives the enforcement decision from a status.
//
// Only StatusExpired and StatusInvalid block writes. Unlicensed, valid and grace
// all allow them: an unlicensed fresh install has to be configurable, and grace
// exists so a renewal does not become an outage.
func Enforce(status Status) Decision {
	switch status {
	case StatusExpired:
		return Decision{
			Status:      status,
			AllowWrites: false,
			Reason:      "the licence has expired; DHCP and DNS keep serving, configuration changes are refused until a new licence is installed",
		}
	case StatusInvalid:
		return Decision{
			Status:      status,
			AllowWrites: false,
			Reason:      "the installed licence could not be verified; configuration changes are refused",
		}
	case StatusGrace:
		return Decision{
			Status:      status,
			AllowWrites: true,
			Reason:      "the licence has expired and is in its grace period; install a new licence before it ends",
		}
	case StatusValid:
		return Decision{Status: status, AllowWrites: true, Reason: "the licence is current"}
	default:
		return Decision{Status: StatusUnlicensed, AllowWrites: true, Reason: "no licence is installed"}
	}
}

// ClockGuard detects a clock that was moved backwards after the installation
// observed a later time.
//
// This is the honest bound on clock trust: a licence cannot be protected from an
// operator who sets the clock back before first use, but rolling it back after
// the installation has already seen a later date is detectable and is treated as
// tampering.
type ClockGuard struct {
	// HighestSeen is the newest wall-clock instant this installation recorded.
	HighestSeen time.Time
}

// Observe records now and reports whether it went backwards beyond tolerance.
//
// The tolerance absorbs an NTP correction, which is normal and must not look
// like tampering.
func (g *ClockGuard) Observe(now time.Time, tolerance time.Duration) (rolledBack bool) {
	now = now.UTC()
	if g.HighestSeen.IsZero() {
		g.HighestSeen = now
		return false
	}
	if now.Add(tolerance).Before(g.HighestSeen) {
		return true
	}
	if now.After(g.HighestSeen) {
		g.HighestSeen = now
	}
	return false
}
