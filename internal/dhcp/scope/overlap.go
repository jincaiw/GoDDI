package scope

import (
	"errors"
	"fmt"
	"math/big"
	"net"
	"sort"
)

// ErrPoolOverlap marks a conflict with another enabled scope.
var ErrPoolOverlap = errors.New("address range overlaps an enabled scope")

// ipToBig converts an address to an integer for numeric comparison.
func ipToBig(ip net.IP) *big.Int {
	if ip == nil {
		return nil
	}
	if v4 := ip.To4(); v4 != nil {
		return new(big.Int).SetBytes(v4)
	}
	return new(big.Int).SetBytes(ip.To16())
}

// poolOverlap reports whether two [start,end] ranges share any address.
//
// Comparison is numeric, not lexicographic on bytes: 192.0.2.9 and 192.0.2.10
// compare wrongly byte-wise at the last octet, and an overlap check that misses
// that is worse than none.
func poolOverlap(aStart, aEnd, bStart, bEnd net.IP) bool {
	a1, a2 := ipToBig(aStart), ipToBig(aEnd)
	b1, b2 := ipToBig(bStart), ipToBig(bEnd)
	if a1 == nil || a2 == nil || b1 == nil || b2 == nil {
		return false
	}
	return a1.Cmp(b2) <= 0 && b1.Cmp(a2) <= 0
}

// validateNoOverlap refuses a scope whose pool shares an address with another
// enabled scope's pool.
//
// The lease store's uniqueness is per (scope_id, ip_address), and the allocator
// looks for held rows within one scope. Two enabled scopes with overlapping
// ranges therefore hand the same address to two different clients with nothing
// anywhere to notice. IPAM already refuses overlapping subnets per space; this is
// the equivalent guard for the DHCP side, which had none.
func (m *Manager) validateNoOverlap(opts ScopeOptions, excludeID string) error {
	start := net.ParseIP(opts.StartIP)
	end := net.ParseIP(opts.EndIP)
	if start == nil || end == nil {
		// Range validation reports this; nothing to compare here.
		return nil
	}

	rows, err := m.db.Query(`
		SELECT id, name, start_ip, end_ip FROM dhcp_scopes
		WHERE enabled = 1 AND start_ip IS NOT NULL AND end_ip IS NOT NULL`)
	if err != nil {
		return fmt.Errorf("failed to check for overlapping scopes: %w", err)
	}
	defer rows.Close()

	type existing struct{ id, name, start, end string }
	var all []existing
	for rows.Next() {
		var e existing
		if err := rows.Scan(&e.id, &e.name, &e.start, &e.end); err != nil {
			return fmt.Errorf("failed to read a scope while checking overlaps: %w", err)
		}
		all = append(all, e)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("failed to read scopes while checking overlaps: %w", err)
	}

	// Sorted so the reported conflict is stable across runs.
	sort.Slice(all, func(i, j int) bool { return all[i].id < all[j].id })
	for _, e := range all {
		if e.id == excludeID {
			continue
		}
		es, ee := net.ParseIP(e.start), net.ParseIP(e.end)
		if es == nil || ee == nil {
			continue
		}
		if poolOverlap(start, end, es, ee) {
			return fmt.Errorf(
				"%w: %s-%s conflicts with %q (%s-%s)", ErrPoolOverlap,
				opts.StartIP, opts.EndIP, e.name, e.start, e.end)
		}
	}
	return nil
}
