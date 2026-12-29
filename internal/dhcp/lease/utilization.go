package lease

import (
	"encoding/binary"
	"fmt"
	"net"
	"slices"
	"sort"

	"github.com/jincaiw/GoDDI/internal/dhcp/leasepolicy"
)

// ScopeUsage is one DHCP scope's address utilisation.
//
// Held is the number of distinct addresses the pool cannot hand out: active
// bindings, outstanding offers, conflict quarantines and enabled reservations.
// The lease status list comes from heldStatuses, while the reservation clause
// mirrors FindAvailableIP. Counting distinct IPs keeps a historical conflict
// row from inflating capacity when another held row already occupies the same
// address.
type ScopeUsage struct {
	// Scope is the scope identifier. It is the metric label because names are
	// neither unique nor stable, and a renamed scope must not become a second
	// time series.
	Scope string
	Name  string
	// Active counts current bindings, not offers, reservations or quarantines.
	Active int
	// Reserved is the number of enabled in-pool reservations (may overlap a binding).
	Reserved int
	// Held includes elapsed bindings until the allocator's sweep frees them.
	Held int
	// Pool is the number of addresses the pool spans.
	Pool int
	// Ratio is Held over Pool. Zero for a pool with no addresses.
	Ratio float64
}

// ScopeUtilization reports every enabled scope's utilisation in one pass.
//
// Disabled scopes are left out. They allocate nothing, so a ratio for one is
// not a capacity signal -- an alert written against it would fire on a scope
// that was deliberately switched off.
//
// A read transaction keeps the optional IPAM projection and lease facts
// consistent. Each set is read once, regardless of the number of scopes.
func (m *Manager) ScopeUtilization() ([]ScopeUsage, error) {
	tx, err := m.db.Begin()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var hasFence bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='ipam_fenced_addresses')").Scan(&hasFence); err != nil {
		return nil, err
	}
	var fenced []uint32
	if hasFence {
		rows, err := tx.Query("SELECT ip_address FROM ipam_fenced_addresses")
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var raw string
			if err := rows.Scan(&raw); err != nil {
				rows.Close()
				return nil, err
			}
			if ip := net.ParseIP(raw).To4(); ip != nil {
				fenced = append(fenced, binary.BigEndian.Uint32(ip))
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		slices.Sort(fenced)
		fenced = slices.Compact(fenced)
	}
	placeholders, args := heldStatusPlaceholders()
	rows, err := tx.Query(`
        SELECT s.id,s.name,s.start_ip,s.end_ip,COALESCE(f.ip_address,''),COALESCE(f.active,0),COALESCE(f.reserved,0)
        FROM dhcp_scopes s
        LEFT JOIN (
            SELECT scope_id,ip_address,MAX(active) active,MAX(reserved) reserved
            FROM (
                SELECT scope_id,ip_address,CASE WHEN status='active' THEN COALESCE(`+leasepolicy.LiveSQL+`,2) ELSE 0 END active,0 reserved FROM dhcp_leases
                WHERE status IN (`+placeholders+`)
                UNION ALL
                SELECT scope_id,ip_address,0,1 FROM dhcp_reservations WHERE enabled=1
            ) GROUP BY scope_id,ip_address
        ) f ON f.scope_id=s.id WHERE s.enabled=1 ORDER BY s.id`, args...)
	if err != nil {
		return nil, fmt.Errorf("reading scope utilisation: %w", err)
	}
	defer rows.Close()
	var out []ScopeUsage
	var lo, hi uint32
	for rows.Next() {
		var id, name, first, last, raw string
		var active, reserved int
		if err := rows.Scan(&id, &name, &first, &last, &raw, &active, &reserved); err != nil {
			return nil, err
		}
		// MAX preserves the unknown marker even if another binding overlaps.
		if active == 2 {
			return nil, fmt.Errorf("scope %s has an unreadable active lease expiry: %w", id, leasepolicy.ErrInvalidLeaseTime)
		}
		if len(out) == 0 || out[len(out)-1].Scope != id {
			u := ScopeUsage{Scope: id, Name: name, Pool: poolSize(first, last)}
			if u.Pool > 0 {
				lo, hi, _ = ipv4Range(first, last)
				start, _ := slices.BinarySearch(fenced, lo)
				end := sort.Search(len(fenced), func(i int) bool { return fenced[i] > hi })
				u.Held = end - start
			}
			out = append(out, u)
		}
		u := &out[len(out)-1]
		u.Active += active
		ip := net.ParseIP(raw).To4()
		if u.Pool == 0 || ip == nil {
			continue
		}
		n := binary.BigEndian.Uint32(ip)
		if n < lo || n > hi {
			continue
		}
		u.Reserved += reserved
		if _, found := slices.BinarySearch(fenced, n); !found {
			u.Held++
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if out[i].Pool > 0 {
			out[i].Ratio = float64(out[i].Held) / float64(out[i].Pool)
		}
	}
	return out, nil
}

// poolSize counts the addresses from start to end inclusive.
//
// A range that does not parse, is not IPv4, or runs backwards yields zero
// rather than a guess. Zero makes the ratio zero, which understates a full
// pool; a made-up denominator would overstate an empty one, and the second
// mistake is the one that silences the alert.
func poolSize(startIP, endIP string) int {
	start := net.ParseIP(startIP)
	end := net.ParseIP(endIP)
	if start == nil || end == nil {
		return 0
	}
	start4, end4 := start.To4(), end.To4()
	if start4 == nil || end4 == nil {
		return 0
	}
	first := binary.BigEndian.Uint32(start4)
	last := binary.BigEndian.Uint32(end4)
	if last < first {
		return 0
	}
	// Counted in 64 bits so the whole address space does not wrap to zero.
	return int(uint64(last) - uint64(first) + 1)
}
