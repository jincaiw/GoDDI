package v2handler_test

import (
	"testing"

	"github.com/jincaiw/GoDDI/internal/api/v2handler"
)

// Historical rows were written before the kind enum existed. The read path
// must report an absent or unknown kind as the contract's default address
// pool rather than an illegal enum value.
func TestV2PoolKindLegacyDefault(t *testing.T) {
	for _, raw := range []string{"", " ", "legacy-address"} {
		if got := v2handler.LegacyPoolKind(raw); got != "address" {
			t.Fatalf("LegacyPoolKind(%q) = %q, want address", raw, got)
		}
	}
	if got := v2handler.LegacyPoolKind("prefix_delegation"); got != "prefix_delegation" {
		t.Fatalf("prefix_delegation mapped to %q", got)
	}
}
