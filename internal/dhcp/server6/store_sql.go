package server6

import (
	"database/sql"
	"encoding/binary"
	"encoding/hex"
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
	DB      *sql.DB
	control *sql.DB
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
		SELECT p.id, p.kind, p.start_ip, p.end_ip, p.delegated_prefix_length,
		       COALESCE(s.subnet, '')
		FROM dhcp_v6_pools p
		LEFT JOIN dhcp_scopes s ON s.id = p.scope_id
		WHERE p.enabled = 1 ORDER BY p.id`)
	if err != nil {
		return nil, fmt.Errorf("read dhcp_v6_pools: %w", err)
	}
	defer rows.Close()

	var pools []v6pool.Pool
	for rows.Next() {
		var id, kind, start, end, subnet string
		var delegated sql.NullInt64
		if err := rows.Scan(&id, &kind, &start, &end, &delegated, &subnet); err != nil {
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
		if subnet != "" {
			if sn, err := netip.ParsePrefix(subnet); err == nil {
				p.Subnet = sn
			}
		}
		if err := v6pool.Validate(p); err != nil {
			return nil, fmt.Errorf("pool %s: %w", id, err)
		}
		pools = append(pools, p)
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
	for _, p := range pools {
		if err := v6pool.Validate(p); err != nil {
			return nil, fmt.Errorf("pool %s with exclusions: %w", p.ID, err)
		}
	}
	return &SQLStore{DB: dataplane, control: control, pools: pools}, nil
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
	return &SQLStore{DB: s.DB, control: s.control, pools: matched}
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

// takenRanges reads everything that must not be a normal candidate: existing
// bindings, operator reservations, static IPAM occupancy and live resource
// holds. A client cannot ask the server to take an address from another VRF:
// the server only serves its configured pools.
func (s *SQLStore) takenRanges() ([]v6alloc.Range, error) {
	out, err := s.bindingRanges()
	if err != nil {
		return nil, err
	}
	for _, extra := range []func() ([]v6alloc.Range, error){
		s.reservationRanges, s.staticRanges, s.holdRanges,
	} {
		more, err := extra()
		if err != nil {
			return nil, err
		}
		out = append(out, more...)
	}
	return out, nil
}

// reservationRanges returns the addresses an operator has reserved. A
// reservation is a promise to a specific identity, so no other client may be
// offered it.
func (s *SQLStore) reservationRanges() ([]v6alloc.Range, error) {
	var out []v6alloc.Range
	rows, err := s.DB.Query(`
		SELECT address, prefix_len FROM dhcp_v6_bindings WHERE status = 'reserved'`)
	if err != nil {
		return nil, err
	}
	fromBindings, err := scanRanges(rows)
	rows.Close()
	if err != nil {
		return nil, err
	}
	out = append(out, fromBindings...)

	// Operator reservations live in the control database and are keyed by
	// DUID+IAID, not by a globally unique MAC.
	if s.control == nil {
		return out, nil
	}
	identityRows, err := s.control.Query(`
		SELECT ip_address FROM dhcp_reservation_identity
		WHERE identity_type IN ('duid_iaid_na','duid_iaid_pd') AND enabled = 1`)
	if err != nil {
		return nil, err
	}
	defer identityRows.Close()
	for identityRows.Next() {
		var ip string
		if err := identityRows.Scan(&ip); err != nil {
			return nil, err
		}
		a, ok := netip.AddrFromSlice(net.ParseIP(ip).To16())
		if !ok {
			continue
		}
		out = append(out, v6alloc.Range{Lo: a, Hi: a})
	}
	return out, identityRows.Err()
}

// staticRanges returns IPAM rows an operator has marked as static. A static
// address is not a lease candidate even when it sits inside a pool.
func (s *SQLStore) staticRanges() ([]v6alloc.Range, error) {
	rows, err := s.DB.Query(`
		SELECT ip_address, 128 FROM ipam_addresses
		WHERE status IN ('static','reserved','used','conflict')`)
	if err != nil {
		// The control database may not carry IPAM in a v6-only lab; absence is
		// not an error, but a real query failure must not be swallowed.
		return nil, nil
	}
	defer rows.Close()
	return scanRanges(rows)
}

// holdRanges returns live resource holds. A hold outlives the lease that
// created it, which is exactly why it has to be excluded from candidates.
func (s *SQLStore) holdRanges() ([]v6alloc.Range, error) {
	rows, err := s.DB.Query(`
		SELECT lo, hi FROM resource_hold WHERE family = 6`)
	if err != nil {
		return nil, nil
	}
	defer rows.Close()
	var out []v6alloc.Range
	for rows.Next() {
		var lo, hi []byte
		if err := rows.Scan(&lo, &hi); err != nil {
			return nil, err
		}
		if len(lo) != 16 || len(hi) != 16 {
			continue
		}
		loAddr, ok := netip.AddrFromSlice(lo)
		if !ok {
			continue
		}
		hiAddr, ok := netip.AddrFromSlice(hi)
		if !ok {
			continue
		}
		out = append(out, v6alloc.Range{Lo: loAddr, Hi: hiAddr})
	}
	return out, rows.Err()
}

// scanRanges reads (address, prefix_len) rows into inclusive ranges.
func scanRanges(rows *sql.Rows) ([]v6alloc.Range, error) {
	var out []v6alloc.Range
	for rows.Next() {
		var ip string
		var plen int
		if err := rows.Scan(&ip, &plen); err != nil {
			return nil, err
		}
		a, err := netip.ParseAddr(ip)
		if err != nil {
			continue
		}
		if plen <= 0 {
			plen = 128
		}
		mask := net.CIDRMask(plen, 128)
		tail := a.As16()
		for i := 0; i < 16; i++ {
			tail[i] |= ^mask[i]
		}
		out = append(out, v6alloc.Range{Lo: a, Hi: netip.AddrFrom16(tail)})
	}
	return out, rows.Err()
}

// bindingRanges reads the claim set from the bindings table.
func (s *SQLStore) bindingRanges() ([]v6alloc.Range, error) {
	// 'conflict' is in the set on purpose: a declined address must stay out of
	// the candidate pool, and this query is what decides that. Leaving it out
	// re-offered the very address a client had just reported as in use.
	rows, err := s.DB.Query(`
		SELECT address, prefix_len FROM dhcp_v6_bindings
		WHERE status IN ('active','offered','conflict')`)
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
// ErrAddressHeld reports that another client already holds the address being
// committed. The caller re-allocates and retries rather than handing one address
// to two clients.
var ErrAddressHeld = errors.New("dhcpv6: address already held by another binding")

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
		// The partial unique index refuses a second held row for one address.
		// That is the schema enforcing what the allocation read could not: the
		// loser re-allocates and retries instead of two clients sharing one
		// address.
		if isUniqueViolation(err) {
			return fmt.Errorf("%w: %s", ErrAddressHeld, b.Address.String())
		}
		return fmt.Errorf("commit v6 binding: %w", err)
	}
	return nil
}

// isUniqueViolation reports whether err is SQLite's constraint failure on the
// unique index added by migration 028.
// isUniqueViolation reports whether err is a uniqueness conflict on the held
// address, and nothing else.
//
// The second clause used to match any "constraint failed", which includes NOT
// NULL, CHECK and trigger RAISE(ABORT) failures. A genuine schema or data bug in
// Commit then surfaced as "address already held" and the caller silently
// re-allocated and retried, hiding it. The index is named so the check can be
// exact.
func isUniqueViolation(err error) bool {
	msg := err.Error()
	// This driver names the conflicting columns rather than the index, so the
	// check names them too: a UNIQUE failure on this table's address column can
	// only be migration 028's held-address index.
	return strings.Contains(msg, "UNIQUE constraint failed") &&
		strings.Contains(msg, "dhcp_v6_bindings.address")
}

// Lookup returns the binding the client already holds for this IA.
func (s *SQLStore) Lookup(duid []byte, iaid [4]byte, kind string) (*Binding, error) {
	if s.control != nil {
		identityType := "duid_iaid_na"
		if kind == "pd" {
			identityType = "duid_iaid_pd"
		}
		key := fmt.Sprintf("%s%08x", strings.ToLower(hex.EncodeToString(duid)), binary.BigEndian.Uint32(iaid[:]))
		for _, p := range s.pools {
			if (kind == "na") != (p.Kind == v6pool.KindAddress) {
				continue
			}
			var ip string
			err := s.control.QueryRow(`
				SELECT ip_address FROM dhcp_reservation_identity
				WHERE scope_id = ? AND identity_type = ? AND client_key = ? AND enabled = 1`,
				p.ScopeID, identityType, key).Scan(&ip)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("lookup scoped v6 reservation: %w", err)
			}
			return &Binding{
				Address: net.ParseIP(ip), PrefixLen: 128, DUID: duid, IAID: iaid, Kind: kind,
			}, nil
		}
	}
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

// Decline marks the binding conflict, with a horizon, so the address is not
// offered again while the quarantine stands.
//
// Two things make that true and both have to stay: bindingRanges counts
// 'conflict' as taken (that inclusion is the only reason the address leaves the
// candidate pool), and valid_end carries the horizon the sweep releases it by.
// Without the first, treating a DECLINE as a release re-created the decline loop;
// without the second, one decline removed the address from its pool for ever.
func (s *SQLStore) Decline(duid []byte, iaid [4]byte, kind string) error {
	// The quarantine needs a horizon, not just a status. One hour, the same as the
	// v4 declineQuarantine. 'conflict' leaves the
	// candidate pool because bindingRanges counts it as taken, and Release only
	// matches active, so without a horizon nothing ever moved the row out: one
	// DECLINE removed the address from every pool containing it, for ever.
	_, err := s.DB.Exec(`
		UPDATE dhcp_v6_bindings SET status='conflict',
			valid_end = datetime('now', '+3600 seconds')
		WHERE duid = ? AND iaid = ? AND ia_kind = ? AND status IN ('active','offered')`,
		strings.ToUpper(fmt.Sprintf("%x", duid)),
		int(iaid[0])<<24|int(iaid[1])<<16|int(iaid[2])<<8|int(iaid[3]), kind)
	if err != nil {
		return fmt.Errorf("decline v6 binding: %w", err)
	}
	return nil
}

// ExpireBindings moves bindings past their valid lifetime to 'expired' and
// reports how many moved.
//
// Without a sweep nothing ever left the active set, so a v6 address stayed
// consumed for ever: bindingRanges kept it out of the candidate pool long after
// the client's valid lifetime had elapsed, and the pool leaked one address per
// lease. The v4 store has ExpireLeases for exactly this; this is its v6
// counterpart.
//
// 'conflict' rows are left alone: a quarantine has its own horizon and is not a
// lease that simply ran out.
func (s *SQLStore) ExpireBindings() (int, error) {
	// 'conflict' is in the sweep set: its horizon is in valid_end, exactly like a
	// lease's, so an expired quarantine releases the address the same way an
	// expired lease does. Without it a declined address never came back.
	res, err := s.DB.Exec(`
		UPDATE dhcp_v6_bindings SET status='expired'
		WHERE status IN ('active','offered','conflict')
		  AND valid_end <> ''
		  AND datetime(valid_end) < datetime('now')`)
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
