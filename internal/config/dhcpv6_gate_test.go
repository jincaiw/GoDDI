package config

import (
	"strings"
	"testing"
)

// DHCPv6 is an R3 lab capability. A config that enables it without an explicit
// lab declaration, or on the IPv4-only WAL path, must fail at startup rather
// than silently starting a listener that cannot honour the contract.
func TestDHCPv6CannotBeEnabledForProduction(t *testing.T) {
	base := Config{DHCP: DHCPConfig{}, DHCPv6: DHCPv6Config{
		Enabled: true, Interfaces: []string{"eth0"},
	}}
	if err := base.DHCPv6.Validate(base); err == nil ||
		!strings.Contains(err.Error(), "lab_only") {
		t.Fatalf("err = %v, want a lab_only refusal", err)
	}

	lab := base
	lab.DHCPv6.LabOnly = true
	if err := lab.DHCPv6.Validate(lab); err != nil {
		t.Fatalf("an explicit lab config must be accepted: %v", err)
	}

	wal := lab
	wal.DHCP.LeaseStore = "wal"
	if err := wal.DHCPv6.Validate(wal); err == nil ||
		!strings.Contains(err.Error(), "lease_store=wal") {
		t.Fatalf("err = %v, want a wal incompatibility refusal", err)
	}

	noIfaces := lab
	noIfaces.DHCPv6.Interfaces = nil
	if err := noIfaces.DHCPv6.Validate(noIfaces); err == nil ||
		!strings.Contains(err.Error(), "interface") {
		t.Fatalf("err = %v, want an explicit interface refusal", err)
	}

	off := Config{}
	if err := off.DHCPv6.Validate(off); err != nil {
		t.Fatalf("disabled DHCPv6 must be accepted with no other fields: %v", err)
	}
}
