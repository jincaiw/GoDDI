package config

import (
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
)

// LicenseConfig configures offline licence verification.
//
// The public key is compiled into the deployment's configuration rather than
// hard-coded in the binary so a vendor key rotation does not need a rebuild, and
// so a test installation can verify licences signed with a test key. An empty
// public key disables enforcement entirely, which is the correct default for a
// build that is not shipping licences yet.
type LicenseConfig struct {
	// PublicKey is the base64 Ed25519 public key licences are verified against.
	PublicKey string `yaml:"public_key"`
	// File is where the installed licence document is read from. It is written
	// by the install endpoint and read at startup, so a restart keeps the
	// licence that was installed at runtime.
	File string `yaml:"file"`
	// ClockToleranceSeconds is how far the wall clock may go backwards before it
	// is treated as tampering. It absorbs an NTP correction.
	ClockToleranceSeconds int `yaml:"clock_tolerance_seconds"`
}

// DefaultLicenseFile is where the licence lives when no path is configured.
const DefaultLicenseFile = "license.json"

// Validate refuses a malformed public key at startup rather than marking every
// licence invalid at runtime.
//
// The tolerance is checked even when enforcement is off: a negative value is a
// configuration mistake either way, and silently ignoring it until someone
// enables a key would hide the mistake until the day it matters.
func (c LicenseConfig) Validate() error {
	if c.ClockToleranceSeconds < 0 {
		return fmt.Errorf("license.clock_tolerance_seconds must not be negative")
	}
	if c.PublicKey == "" {
		return nil
	}
	if _, err := decodePublicKey(c.PublicKey); err != nil {
		return fmt.Errorf("license.public_key: %w", err)
	}
	return nil
}

// Enabled reports whether licence enforcement is configured.
func (c LicenseConfig) Enabled() bool { return c.PublicKey != "" }

// Tolerance is the clock tolerance, defaulting to one hour when unset.
func (c LicenseConfig) Tolerance() int {
	if c.ClockToleranceSeconds <= 0 {
		return 3600
	}
	return c.ClockToleranceSeconds
}

// decodePublicKey parses a base64 Ed25519 public key.
func decodePublicKey(s string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("not base64: %v", err)
	}
	if len(raw) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("must be %d bytes, got %d", ed25519.PublicKeySize, len(raw))
	}
	return raw, nil
}

// PublicKeyBytes returns the decoded key, or nil when enforcement is disabled.
func (c LicenseConfig) PublicKeyBytes() ed25519.PublicKey {
	if c.PublicKey == "" {
		return nil
	}
	raw, err := decodePublicKey(c.PublicKey)
	if err != nil {
		return nil
	}
	return ed25519.PublicKey(raw)
}
