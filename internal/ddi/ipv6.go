package ddi

import (
	"context"
	"database/sql"
	"errors"
	"math/big"
	"net/netip"
	"slices"

	"github.com/jincaiw/GoDDI/internal/dhcp/server6"
	"github.com/jincaiw/GoDDI/internal/dhcp/v6alloc"
)

type V6Space struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}
type V6Prefix struct {
	ID        string `json:"id"`
	CIDR      string `json:"cidr"`
	Name      string `json:"name"`
	Depth     int    `json:"depth"`
	Container bool   `json:"container"`
	ParentID  string `json:"parent_id,omitempty"`
	p         netip.Prefix
}
type V6Plan struct {
	Spaces     []V6Space  `json:"spaces"`
	SpaceID    string     `json:"space_id"`
	Prefixes   []V6Prefix `json:"prefixes"`
	Selected   string     `json:"selected"`
	ChildBits  int        `json:"child_bits"`
	Total      string     `json:"total,omitempty"`
	Available  string     `json:"available,omitempty"`
	Candidates []string   `json:"candidates"`
	Blocked    string     `json:"blocked,omitempty"`
	Basis      string     `json:"basis"`
}

func prefix6(cidr string) (netip.Prefix, error) {
	p, err := netip.ParsePrefix(cidr)
	if err != nil || !p.Addr().Is6() || p.Addr().Is4In6() || p.Masked() != p {
		return netip.Prefix{}, errors.New("invalid IPv6 network")
	}
	return p, nil
}

func (p *V6Plan) loadTree(ctx context.Context, tx *sql.Tx) ([]netip.Prefix, error) {
	rows, err := tx.QueryContext(ctx, `SELECT a.id,a.name,s.id,s.name,s.cidr,s.kind='CONTAINER'
 FROM ipam_subnets s JOIN ipam_spaces a ON a.id=s.space_id
 WHERE s.lifecycle_state='active' AND a.lifecycle_state='active' AND instr(s.cidr,':')>0
 ORDER BY a.name,a.id,s.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var other []netip.Prefix
	for rows.Next() {
		var space V6Space
		var n V6Prefix
		if err = rows.Scan(&space.ID, &space.Name, &n.ID, &n.Name, &n.CIDR, &n.Container); err != nil {
			return nil, err
		}
		if len(p.Spaces) == 0 || p.Spaces[len(p.Spaces)-1].ID != space.ID {
			p.Spaces = append(p.Spaces, space)
		}
		if p.SpaceID == "" {
			p.SpaceID = space.ID
		}
		n.p, err = prefix6(n.CIDR)
		if err != nil {
			return nil, err
		}
		if p.SpaceID != space.ID {
			other = append(other, n.p)
			continue
		}
		p.Prefixes = append(p.Prefixes, n)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if len(p.Prefixes) == 0 && p.SpaceID != "" {
		return nil, ErrInput
	}
	// Sort by network and then enclosing length. Only the ancestors of the
	// current address are kept on the stack, even when IPAM is a flat import.
	slices.SortFunc(p.Prefixes, func(a, b V6Prefix) int {
		if cmp := a.p.Addr().Compare(b.p.Addr()); cmp != 0 {
			return cmp
		}
		return a.p.Bits() - b.p.Bits()
	})
	var stack []*V6Prefix
	for i := range p.Prefixes {
		n := &p.Prefixes[i]
		for len(stack) > 0 && !stack[len(stack)-1].p.Contains(n.p.Addr()) {
			stack = stack[:len(stack)-1]
		}
		if len(stack) > 0 {
			parent := stack[len(stack)-1]
			if parent.p == n.p {
				return nil, errors.New("duplicate IPv6 prefix in one address space")
			}
			n.ParentID = parent.ID
		}
		n.Depth = len(stack)
		stack = append(stack, n)
	}
	return other, nil
}

// PrefixPlan previews possible boundaries only. The IPv4 scope publication
// path remains separate, and this read never reserves or releases a resource.
func PrefixPlan(ctx context.Context, control, live *sql.DB, space, id string, bits int, includePools bool) (*V6Plan, error) {
	plan := &V6Plan{SpaceID: space, Spaces: []V6Space{}, Prefixes: []V6Prefix{}, Candidates: []string{}, Basis: "ipam"}
	tx, err := control.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	other, err := plan.loadTree(ctx, tx)
	if err != nil {
		return nil, err
	}
	if len(plan.Prefixes) == 0 {
		if id != "" || bits != 0 {
			return nil, ErrInput
		}
		return plan, nil
	}
	if id == "" {
		id = plan.Prefixes[0].ID
	}
	index := slices.IndexFunc(plan.Prefixes, func(p V6Prefix) bool { return p.ID == id })
	if index < 0 {
		return nil, ErrInput
	}
	plan.Selected = id
	parent := plan.Prefixes[index].p
	if parent.Bits() == 128 {
		plan.Blocked = "host"
		return plan, nil
	}
	if bits == 0 {
		bits = 64
		if parent.Bits() >= 64 {
			bits = min(128, parent.Bits()+8)
		}
	}
	if bits <= parent.Bits() || bits > 128 {
		return nil, ErrInput
	}
	plan.ChildBits = bits
	plan.Total = new(big.Int).Lsh(big.NewInt(1), uint(bits-parent.Bits())).String()
	for _, sn := range other {
		if sn.Overlaps(parent) {
			plan.Blocked = "spaces"
			return plan, nil
		}
	}
	var taken []v6alloc.Range
	for _, n := range plan.Prefixes {
		if n.ParentID == id {
			taken = append(taken, v6alloc.Range{Lo: n.p.Addr(), Hi: v6alloc.Last(n.p)})
		}
	}
	occupied, err := ipamClaims(ctx, tx, plan.SpaceID, parent)
	if err != nil {
		return nil, err
	}
	taken = append(taken, occupied...)
	if includePools {
		pools, err := configuredClaims(ctx, tx, parent)
		if err != nil {
			return nil, err
		}
		taken = append(taken, pools...)
		plan.Basis = "configured"
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	if includePools && live != nil {
		claims, err := server6.DataPlaneClaims(ctx, live)
		if err != nil {
			return nil, err
		}
		plan.Basis = "observed"
		taken = append(taken, claims...)
	}
	free, sample, err := v6alloc.Available(parent, bits, taken, 8)
	if err != nil {
		return nil, err
	}
	plan.Available = free.String()
	for _, p := range sample {
		plan.Candidates = append(plan.Candidates, p.String())
	}
	return plan, nil
}

func ipamClaims(ctx context.Context, tx *sql.Tx, space string, parent netip.Prefix) ([]v6alloc.Range, error) {
	rows, err := tx.QueryContext(ctx, `SELECT a.ip_address FROM ipam_addresses a JOIN ipam_subnets s ON a.subnet_id=s.id
 WHERE s.space_id=? AND instr(a.ip_address,':')>0 AND a.status!='available'`, space)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []v6alloc.Range
	for rows.Next() {
		var raw string
		if err = rows.Scan(&raw); err != nil {
			return nil, err
		}
		ip, err := netip.ParseAddr(raw)
		if err != nil || ip.Is4In6() || ip.Zone() != "" {
			return nil, errors.New("invalid IPv6 address")
		}
		if parent.Contains(ip) {
			out = append(out, v6alloc.Range{Lo: ip, Hi: ip})
		}
	}
	return out, rows.Err()
}

func configuredClaims(ctx context.Context, tx *sql.Tx, parent netip.Prefix) ([]v6alloc.Range, error) {
	// A configured pool is already allocated even before the first lease.
	rows, err := tx.QueryContext(ctx, `SELECT p.start_ip,p.end_ip,p.kind,COALESCE(p.delegated_prefix_length,0)
 FROM dhcp_v6_pools p JOIN dhcp_scopes s ON s.id=p.scope_id WHERE p.enabled=1 AND s.enabled=1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []v6alloc.Range
	for rows.Next() {
		var lo, hi, kind string
		var bits int
		if err = rows.Scan(&lo, &hi, &kind, &bits); err != nil {
			return nil, err
		}
		first, err := netip.ParseAddr(lo)
		if err != nil {
			return nil, err
		}
		last, err := netip.ParseAddr(hi)
		if err != nil {
			return nil, err
		}
		if kind == "prefix_delegation" {
			if bits < 1 || bits > 128 || netip.PrefixFrom(first, bits).Masked().Addr() != first || netip.PrefixFrom(last, bits).Masked().Addr() != last {
				return nil, errors.New("invalid delegation boundary")
			}
			last = v6alloc.Last(netip.PrefixFrom(last, bits))
		}
		if !first.Is6() || !last.Is6() || first.Is4In6() || last.Is4In6() || first.Zone() != "" || last.Zone() != "" || last.Less(first) {
			return nil, errors.New("invalid IPv6 pool")
		}
		if !last.Less(parent.Addr()) && !v6alloc.Last(parent).Less(first) {
			out = append(out, v6alloc.Range{Lo: first, Hi: last})
		}
	}
	return out, rows.Err()
}
