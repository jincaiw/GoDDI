package scope

import (
	"strings"
	"testing"
)

// H5: two enabled scopes whose ranges overlap hand the same address to two
// clients. The lease store's uniqueness is per (scope_id, ip_address) and the
// allocator looks for held rows inside one scope, so nothing noticed. IPAM
// refuses overlapping subnets per space; the DHCP side had no equivalent.
func TestAnOverlappingScopeIsRefused(t *testing.T) {
	m := NewManager(newScopeCrudDB(t))

	first, err := m.CreateScope(ScopeOptions{
		Name: "lan", Subnet: "192.0.2.0/24",
		StartIP: "192.0.2.100", EndIP: "192.0.2.150",
	})
	if err != nil {
		t.Fatalf("first scope: %v", err)
	}

	// A range that shares addresses with the first one.
	_, err = m.CreateScope(ScopeOptions{
		Name: "guest", Subnet: "192.0.2.0/24",
		StartIP: "192.0.2.140", EndIP: "192.0.2.200",
	})
	if err == nil {
		t.Fatal("a scope overlapping an enabled scope was created; one address would go to two clients")
	}
	if !strings.Contains(err.Error(), "overlaps") {
		t.Fatalf("the refusal did not name the overlap: %v", err)
	}

	// Adjacent ranges are fine: the check must not forbid neighbours.
	if _, err := m.CreateScope(ScopeOptions{
		Name: "later", Subnet: "192.0.2.0/24",
		StartIP: "192.0.2.151", EndIP: "192.0.2.200",
	}); err != nil {
		t.Fatalf("an adjacent range was refused: %v", err)
	}

	// Editing a range into an overlap is refused too, and the scope being
	// edited is not compared with itself.
	start, end := "192.0.2.140", "192.0.2.160"
	_, err = m.UpdateScope(first.ID, ScopeOptions{
		StartIP: start, EndIP: end,
	})
	if err == nil {
		t.Fatal("a scope was edited into an overlap with another enabled scope")
	}

	// A no-op edit of the first scope is still allowed: it does not overlap
	// itself.
	if _, err := m.UpdateScope(first.ID, ScopeOptions{
		StartIP: "192.0.2.100", EndIP: "192.0.2.150",
	}); err != nil {
		t.Fatalf("a scope was refused because it overlaps itself: %v", err)
	}
}

// Numeric comparison, not lexicographic: 192.0.2.9 sorts after 192.0.2.10 as
// bytes, and a check that misses that lets a real overlap through.
func TestOverlapComparesAddressesNumerically(t *testing.T) {
	m := NewManager(newScopeCrudDB(t))
	if _, err := m.CreateScope(ScopeOptions{
		Name: "low", Subnet: "192.0.2.0/24",
		StartIP: "192.0.2.9", EndIP: "192.0.2.9",
	}); err != nil {
		t.Fatalf("first scope: %v", err)
	}
	if _, err := m.CreateScope(ScopeOptions{
		Name: "other", Subnet: "192.0.2.0/24",
		StartIP: "192.0.2.9", EndIP: "192.0.2.11",
	}); err == nil {
		t.Fatal("a single-address overlap was missed; the comparison is not numeric")
	}
}
