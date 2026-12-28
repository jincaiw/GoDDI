package server6

import (
	"database/sql"

	"errors"
	"fmt"
	"net"
	"net/netip"

	"github.com/jincaiw/GoDDI/internal/dhcp/v6alloc"
	"github.com/jincaiw/GoDDI/internal/dhcp/v6pool"
)

// SQLStore persists DHCPv6 bindings in the dataplane tables added by
// migration 020. It uses the v6alloc and v6pool packages for every decision, so
// allocation and validation cannot drift apart from the unit-tested behaviour.
type SQLStore struct {
	DB      *sql.DB
	control *sql.DB
	// Pools are loaded by NewSQLStore. The pool is part of the server's config,
	// not something a DHCP packet may choose.
	pools      []v6pool.Pool
	allPools   []v6pool.Pool
	interfaces map[string]string
}

// NewSQLStore loads the enabled v6 pools from the control database.
//
// The dataplane database holds bindings; the control database defines which
// pools exist. Keeping the two roles separate is what lets a config change be
// reviewed before it becomes an allocation decision.
func NewSQLStore(control, dataplane *sql.DB) (*SQLStore, error) {
	if control == nil || dataplane == nil {
		return nil, errors.New("dhcpv6 store needs both control and dataplane databases")
	}
	rows, err := control.Query(`
		SELECT p.id, p.scope_id, p.kind, p.start_ip, p.end_ip, p.delegated_prefix_length,
		       COALESCE(s.subnet, ''),COALESCE(s.interface,'')
		FROM dhcp_v6_pools p
		JOIN dhcp_scopes s ON s.id = p.scope_id AND s.enabled=1
		WHERE p.enabled = 1 ORDER BY p.id`)
	if err != nil {
		return nil, fmt.Errorf("read dhcp_v6_pools: %w", err)
	}
	defer rows.Close()

	var pools []v6pool.Pool
	interfaces := map[string]string{}
	for rows.Next() {
		var id, scope, kind, start, end, subnet, iface string
		var delegated sql.NullInt64
		if err := rows.Scan(&id, &scope, &kind, &start, &end, &delegated, &subnet, &iface); err != nil {
			return nil, err
		}
		startAddr, err := netip.ParseAddr(start)
		if err != nil {
			return nil, fmt.Errorf("pool %s start %q: %w", id, start, err)
		}
		endAddr, err := netip.ParseAddr(end)
		if err != nil {
			return nil, fmt.Errorf("pool %s end %q: %w", id, end, err)
		}
		p := v6pool.Pool{
			ID: id, ScopeID: scope, Kind: v6pool.Kind(kind), Start: startAddr, End: endAddr,
			ValidSecs: 3600,
		}
		if delegated.Valid {
			p.Delegated = int(delegated.Int64)
		}
		sn, err := netip.ParsePrefix(subnet)
		if err != nil || !sn.Addr().Is6() || sn.Addr().Is4In6() || sn != sn.Masked() || p.ScopeID == "" || p.ID == "" {
			return nil, fmt.Errorf("invalid IPv6 scope for pool %s", id)
		}
		p.Subnet, p.Parent = sn, sn
		if err := v6pool.Validate(p); err != nil {
			return nil, fmt.Errorf("pool %s: %w", id, err)
		}
		pools = append(pools, p)
		interfaces[p.ScopeID] = iface
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Exclusions belong to the pool, so they are loaded with it rather than
	// being an argument a caller could forget.
	exRows, err := control.Query(`
		SELECT pool_id, start_ip, end_ip FROM dhcp_v6_pool_exclusions ORDER BY pool_id, start_ip`)
	if err != nil {
		return nil, fmt.Errorf("read dhcp_v6_pool_exclusions: %w", err)
	}
	defer exRows.Close()
	byID := make(map[string]int, len(pools))
	for i, p := range pools {
		byID[p.ID] = i
	}
	for exRows.Next() {
		var poolID, lo, hi string
		if err := exRows.Scan(&poolID, &lo, &hi); err != nil {
			return nil, err
		}
		idx, ok := byID[poolID]
		if !ok {
			continue
		}
		loAddr, err := netip.ParseAddr(lo)
		if err != nil {
			return nil, fmt.Errorf("exclusion start %q: %w", lo, err)
		}
		hiAddr, err := netip.ParseAddr(hi)
		if err != nil {
			return nil, fmt.Errorf("exclusion end %q: %w", hi, err)
		}
		pools[idx].Exclusions = append(pools[idx].Exclusions, v6pool.Range{Lo: loAddr, Hi: hiAddr})
	}
	if err := exRows.Err(); err != nil {
		return nil, err
	}
	if err := v6pool.ValidateAll(pools); err != nil {
		return nil, err
	}
	if err := checkSpaces(control, pools); err != nil {
		return nil, err
	}
	return &SQLStore{DB: dataplane, control: control, pools: pools, allPools: pools, interfaces: interfaces}, nil
}

// Scoped returns a view that can only allocate from one named pool. It is the
// product-side enforcement of a unique ingress match: a client cannot use an
// option to reach another scope's pool.
func (s *SQLStore) Scoped(poolID string) Store {
	var matched []v6pool.Pool
	for _, p := range s.pools {
		if p.ID == poolID {
			matched = append(matched, p)
		}
	}
	return &SQLStore{DB: s.DB, control: s.control, pools: matched, allPools: s.allPools, interfaces: s.interfaces}
}

// NextAddress selects an address from the first address pool that has room.
func (s *SQLStore) NextAddress(duid []byte, iaid [4]byte, hint net.IP) (net.IP, error) {
	taken, err := s.takenRanges()
	if err != nil {
		return nil, err
	}
	for _, p := range s.pools {
		if p.Kind != v6pool.KindAddress {
			continue
		}
		if hint != nil && hint.To16() != nil && within(hint, p) {
			// A hint is a preference, never a right: honour it only when it is
			// free, and otherwise fall through to normal allocation.
			//
			// The pool's own exclusions have to be checked here too. takenRanges
			// does not carry them -- v6alloc merges them internally when it
			// chooses -- so a hint inside an operator exclusion was honoured, and
			// the exclusion the operator wrote was bypassed by the client simply
			// naming the address.
			h := netip.AddrFrom16([16]byte(hint.To16()))
			ip := net.IP(h.AsSlice())
			if !inRanges(h, taken) && !excludedBy(h, p) {
				return ip, nil
			}
		}
		got, err := v6alloc.NextAddress(p, taken)
		if errors.Is(err, v6alloc.ErrExhausted) {
			continue
		}
		if err != nil {
			return nil, err
		}
		return net.IP(got.AsSlice()), nil
	}
	return nil, nil
}

// excludedBy reports whether an address falls inside one of the pool's
// operator-declared exclusions.
//
// The exclusions live on the pool in v6pool's own Range type, which v6alloc
// merges internally when it chooses a candidate; a hint never goes through that
// path, so it has to ask directly.
func excludedBy(a netip.Addr, p v6pool.Pool) bool {
	for _, ex := range p.Exclusions {
		if !a.Less(ex.Lo) && !ex.Hi.Less(a) {
			return true
		}
	}
	return false
}

// NextPrefix selects a delegated prefix from the first PD pool that has room.
func (s *SQLStore) NextPrefix(duid []byte, iaid [4]byte, hint *net.IPNet) (*net.IPNet, error) {
	taken, err := s.takenRanges()
	if err != nil {
		return nil, err
	}
	for _, p := range s.pools {
		if p.Kind != v6pool.KindPrefixDelegation {
			continue
		}
		got, err := v6alloc.NextPrefix(p, taken)
		if errors.Is(err, v6alloc.ErrExhausted) {
			continue
		}
		if err != nil {
			return nil, err
		}
		return &net.IPNet{IP: net.IP(got.Addr().AsSlice()),
			Mask: net.CIDRMask(got.Bits(), 128)}, nil
	}
	return nil, nil
}

// ExpireBindings moves bindings past their valid lifetime to 'expired' and
// reports how many moved.
//
// A declined address returns to the pool only at the end of quarantine.
func (s *SQLStore) ExpireBindings() (int, error) {
	// 'conflict' is in the sweep set: its horizon is in valid_end, exactly like a
	// lease's, so an expired quarantine releases the address the same way an
	// expired lease does. Without it a declined address never came back.
	res, err := s.DB.Exec(`
		UPDATE dhcp_v6_bindings SET status='expired',changed_at=datetime('now'),generation=generation+1
		WHERE status IN ('active','offered','conflict')
		  AND valid_end <> ''
		  AND datetime(valid_end) <= datetime('now')`)
	if err != nil {
		return 0, fmt.Errorf("expire v6 bindings: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("expire v6 bindings: %w", err)
	}
	return int(n), nil
}

// within reports whether an address lies inside a pool's declared range.
func within(ip net.IP, p v6pool.Pool) bool {
	a, err := netip.ParseAddr(ip.String())
	if err != nil || !a.Is6() {
		return false
	}
	return !a.Less(p.Start) && !p.End.Less(a)
}

// inRanges reports whether an address is already claimed.
func inRanges(a netip.Addr, ranges []v6alloc.Range) bool {
	for _, r := range ranges {
		if !a.Less(r.Lo) && !r.Hi.Less(a) {
			return true
		}
	}
	return false
}

// onInterface permits both IA types for a single direct link. An
// unqualified scope can serve a lab with one scope. Ambiguity is silent.
func (s *SQLStore) onInterface(iface string) *SQLStore {
	var scope string
	var pools []v6pool.Pool
	for _, p := range s.pools {
		if name := s.interfaces[p.ScopeID]; name != "" && name != iface {
			continue
		}
		if scope != "" && scope != p.ScopeID {
			return nil
		}
		scope = p.ScopeID
		pools = append(pools, p)
	}
	if scope == "" {
		return nil
	}
	return &SQLStore{DB: s.DB, control: s.control, pools: pools, allPools: s.allPools, interfaces: s.interfaces}
}
