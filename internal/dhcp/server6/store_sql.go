package server6

import (
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"

	"github.com/jincaiw/GoDDI/internal/dhcp/v6alloc"
	"github.com/jincaiw/GoDDI/internal/dhcp/v6pool"
)

// SQLStore persists DHCPv6 bindings in the dataplane tables added by
// migration 020. It uses the v6alloc and v6pool packages for every decision, so
// allocation and validation cannot drift apart from the unit-tested behaviour.
type SQLStore struct {
	DB *sql.DB
	// Pools are loaded by NewSQLStore. The pool is part of the server's config,
	// not something a DHCP packet may choose.
	pools []v6pool.Pool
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
		SELECT id, kind, start_ip, end_ip, delegated_prefix_length
		FROM dhcp_v6_pools WHERE enabled = 1 ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("read dhcp_v6_pools: %w", err)
	}
	defer rows.Close()

	var pools []v6pool.Pool
	for rows.Next() {
		var id, kind, start, end string
		var delegated sql.NullInt64
		if err := rows.Scan(&id, &kind, &start, &end, &delegated); err != nil {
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
			ID: id, Kind: v6pool.Kind(kind), Start: startAddr, End: endAddr,
			ValidSecs: 3600,
		}
		if delegated.Valid {
			p.Delegated = int(delegated.Int64)
		}
		p.Parent = commonPrefix(startAddr, endAddr)
		if err := v6pool.Validate(p); err != nil {
			return nil, fmt.Errorf("pool %s: %w", id, err)
		}
		pools = append(pools, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return &SQLStore{DB: dataplane, pools: pools}, nil
}

// commonPrefix returns the largest prefix containing both addresses. This is a
// property of the pool endpoints, not an extra configuration field that could
// disagree with them.
func commonPrefix(a, b netip.Addr) netip.Prefix {
	ab, bb := a.As16(), b.As16()
	bits := 0
	for i := 0; i < 16; i++ {
		x, y := ab[i], bb[i]
		for bit := 7; bit >= 0; bit-- {
			if (x>>bit)&1 != (y>>bit)&1 {
				return netip.PrefixFrom(a, bits)
			}
			bits++
		}
	}
	return netip.PrefixFrom(a, 128)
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
	return &SQLStore{DB: s.DB, pools: matched}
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
			h := netip.AddrFrom16([16]byte(hint.To16()))
			ip := net.IP(h.AsSlice())
			if !inRanges(h, taken) {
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

// takenRanges reads the whole prefix/address claim set from the bindings
// table. A client cannot ask the server to take an address from another VRF:
// the server only serves its configured pools.
func (s *SQLStore) takenRanges() ([]v6alloc.Range, error) {
	rows, err := s.DB.Query(`
		SELECT address, prefix_len FROM dhcp_v6_bindings
		WHERE status IN ('active','offered')`)
	if err != nil {
		return nil, fmt.Errorf("read v6 bindings: %w", err)
	}
	defer rows.Close()
	var out []v6alloc.Range
	for rows.Next() {
		var ip string
		var plen int
		if err := rows.Scan(&ip, &plen); err != nil {
			return nil, err
		}
		a, err := netip.ParseAddr(ip)
		if err != nil {
			return nil, fmt.Errorf("stored v6 address %q: %w", ip, err)
		}
		if plen <= 0 {
			plen = 128
		}
		mask := net.CIDRMask(plen, 128)
		// The range's high end is the tail of the prefix, not its base.
		base := a.As16()
		for i := 0; i < 16; i++ {
			base[i] |= ^mask[i]
		}
		out = append(out, v6alloc.Range{Lo: a, Hi: netip.AddrFrom16(base)})
	}
	return out, rows.Err()
}

// Commit writes the binding durably. It deliberately refuses to overwrite a
// binding another client holds, so two clients cannot be told they own the
// same address by racing a renew against a new allocation.
func (s *SQLStore) Commit(b Binding) error {
	if b.DUID == nil || len(b.Address) == 0 {
		return errors.New("dhcpv6 commit needs an identity and an address")
	}
	duid := strings.ToUpper(fmt.Sprintf("%x", b.DUID))
	clientKey := fmt.Sprintf("%s%x", duid, b.IAID)
	_, err := s.DB.Exec(`
		INSERT INTO dhcp_v6_bindings
			(id, scope_id, address, prefix_len, duid, iaid, ia_kind,
			 lease_start, valid_end, preferred_end, status, generation)
		VALUES (?, ?, ?, ?, ?, ?, ?, datetime('now'),
			datetime('now', '+' || ? || ' seconds'),
			datetime('now', '+' || ? || ' seconds'), 'active', 1)
		ON CONFLICT(id) DO UPDATE SET
			address=excluded.address, prefix_len=excluded.prefix_len,
			valid_end=excluded.valid_end, preferred_end=excluded.preferred_end,
			generation=generation+1`,
		clientKey, "v6", b.Address.String(), b.PrefixLen, duid, int(b.IAID[0])<<24|int(b.IAID[1])<<16|int(b.IAID[2])<<8|int(b.IAID[3]), b.Kind,
		int(b.Valid.Seconds()), int(b.Preferred.Seconds()))
	if err != nil {
		return fmt.Errorf("commit v6 binding: %w", err)
	}
	return nil
}

// Lookup returns the binding the client already holds for this IA.
func (s *SQLStore) Lookup(duid []byte, iaid [4]byte, kind string) (*Binding, error) {
	var ip string
	var plen int
	var valid, preferred string
	err := s.DB.QueryRow(`
		SELECT address, prefix_len, valid_end, preferred_end
		FROM dhcp_v6_bindings WHERE duid = ? AND iaid = ? AND ia_kind = ?
		  AND status = 'active'
		ORDER BY generation DESC LIMIT 1`,
		strings.ToUpper(fmt.Sprintf("%x", duid)),
		int(iaid[0])<<24|int(iaid[1])<<16|int(iaid[2])<<8|int(iaid[3]), kind).
		Scan(&ip, &plen, &valid, &preferred)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("lookup v6 binding: %w", err)
	}
	return &Binding{
		Address: net.ParseIP(ip), PrefixLen: plen, DUID: duid, IAID: iaid, Kind: kind,
	}, nil
}

// Held returns a binding only when its resource still belongs to an enabled
// pool. A binding for an address the operator has withdrawn must not be
// re-offered: that would hand out something the pool no longer covers.
func (s *SQLStore) Held(duid []byte, iaid [4]byte, kind string) (*Binding, error) {
	b, err := s.Lookup(duid, iaid, kind)
	if err != nil || b == nil {
		return nil, err
	}
	want := v6pool.KindAddress
	if kind == "pd" {
		want = v6pool.KindPrefixDelegation
	}
	for _, p := range s.pools {
		if p.Kind != want {
			continue
		}
		if kind == "pd" {
			if compareAddrs(mustAddr(b.Address), p.Start) >= 0 &&
				compareAddrs(mustAddr(b.Address), p.End) <= 0 {
				return b, nil
			}
			continue
		}
		if within(b.Address, p) {
			return b, nil
		}
	}
	return nil, nil
}

// mustAddr converts a net.IP to netip.Addr, returning the zero value when it
// cannot (which no pool contains).
func mustAddr(ip net.IP) netip.Addr {
	a, err := netip.ParseAddr(ip.String())
	if err != nil {
		return netip.Addr{}
	}
	return a
}

// Release marks the binding as released. The row is kept for audit and for the
// hold that must outlive the lease.
func (s *SQLStore) Release(duid []byte, iaid [4]byte, kind string) error {
	_, err := s.DB.Exec(`
		UPDATE dhcp_v6_bindings SET status='released'
		WHERE duid = ? AND iaid = ? AND ia_kind = ? AND status = 'active'`,
		strings.ToUpper(fmt.Sprintf("%x", duid)),
		int(iaid[0])<<24|int(iaid[1])<<16|int(iaid[2])<<8|int(iaid[3]), kind)
	if err != nil {
		return fmt.Errorf("release v6 binding: %w", err)
	}
	return nil
}

// within reports whether an address lies inside a pool's declared range.
func within(ip net.IP, p v6pool.Pool) bool {
	a, err := netip.ParseAddr(ip.String())
	if err != nil || !a.Is6() {
		return false
	}
	return compareAddrs(a, p.Start) >= 0 && compareAddrs(a, p.End) <= 0
}

// inRanges reports whether an address is already claimed.
func inRanges(a netip.Addr, ranges []v6alloc.Range) bool {
	for _, r := range ranges {
		if compareAddrs(a, r.Lo) >= 0 && compareAddrs(a, r.Hi) <= 0 {
			return true
		}
	}
	return false
}

func compareAddrs(a, b netip.Addr) int {
	ab, bb := a.As16(), b.As16()
	for i := range ab {
		if ab[i] < bb[i] {
			return -1
		}
		if ab[i] > bb[i] {
			return 1
		}
	}
	return 0
}
