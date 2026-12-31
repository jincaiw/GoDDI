package server6

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/netip"

	"github.com/jincaiw/GoDDI/internal/dhcp/v6alloc"
	"github.com/jincaiw/GoDDI/internal/dhcp/v6pool"
)

// DHCPv6 R3 has no routing-instance selector. Overlap across distinct IPAM
// spaces is ambiguous, even if each subnet is valid on its own.
var ErrAmbiguousSpace = errors.New("IPv6 pool crosses address spaces")

func checkSpaces(control *sql.DB, pools []v6pool.Pool) error {
	if len(pools) == 0 {
		return nil
	}
	rows, err := control.Query(`SELECT s.space_id,s.cidr FROM ipam_subnets s JOIN ipam_spaces a ON a.id=s.space_id
 WHERE s.lifecycle_state='active' AND a.lifecycle_state='active' AND instr(s.cidr,':')>0`)
	if err != nil {
		return err
	}
	defer rows.Close()
	spaces := map[string]string{}
	for rows.Next() {
		var space, cidr string
		if err = rows.Scan(&space, &cidr); err != nil {
			return err
		}
		sn, err := netip.ParsePrefix(cidr)
		if err != nil || !validIPv6(sn.Addr()) {
			return errors.New("invalid IPAM IPv6 subnet")
		}
		end := v6alloc.Last(sn)
		for _, pool := range pools {
			if pool.Start.Compare(end) > 0 || poolEnd(pool).Less(sn.Masked().Addr()) {
				continue
			}
			if prev := spaces[pool.ScopeID]; prev != "" && prev != space {
				return fmt.Errorf("%w: %s", ErrAmbiguousSpace, pool.ID)
			}
			spaces[pool.ScopeID] = space
		}
	}
	return rows.Err()
}

func poolEnd(p v6pool.Pool) netip.Addr {
	if p.Kind == v6pool.KindPrefixDelegation {
		return v6alloc.Last(netip.PrefixFrom(p.End, p.Delegated))
	}
	return p.End
}

type rangeReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func validIPv6(a netip.Addr) bool { return a.Is6() && !a.Is4In6() && a.Zone() == "" }

func resourceRange(raw string, bits int) (v6alloc.Range, error) {
	a, err := netip.ParseAddr(raw)
	p := netip.PrefixFrom(a, bits)
	if err != nil || !validIPv6(a) || bits <= 0 || !p.IsValid() || a != p.Masked().Addr() {
		return v6alloc.Range{}, fmt.Errorf("invalid IPv6 resource %q/%d", raw, bits)
	}
	return v6alloc.Range{Lo: a, Hi: v6alloc.Last(p)}, nil
}

func readRanges(ctx context.Context, q rangeReader, query string, args ...any) ([]v6alloc.Range, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []v6alloc.Range
	for rows.Next() {
		var raw string
		var bits int
		if err = rows.Scan(&raw, &bits); err != nil {
			return nil, err
		}
		r, err := resourceRange(raw, bits)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// DataPlaneClaims is shared by allocation and the IPv6 planner. It includes
// quarantines and unreleased holds regardless of the apparent lease end.
func DataPlaneClaims(ctx context.Context, db *sql.DB) ([]v6alloc.Range, error) {
	if db == nil {
		return nil, errors.New("no DHCPv6 store")
	}
	return liveRanges(ctx, db, "")
}
func liveRanges(ctx context.Context, q rangeReader, renew string) ([]v6alloc.Range, error) {
	out, err := readRanges(ctx, q, `SELECT address,prefix_len FROM dhcp_v6_bindings
 WHERE status IN ('active','offered','reserved','conflict') AND id<>?
 UNION ALL SELECT ip_address,128 FROM ipam_fenced_addresses WHERE instr(ip_address,':')>0`, renew)
	if err != nil {
		return nil, err
	}
	// Some installations keep the IPAM tables beside the serving store.
	var colocated bool
	if err = q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='ipam_addresses')").Scan(&colocated); err != nil {
		return nil, err
	}
	if colocated {
		extra, err := readRanges(ctx, q, staticSQL)
		if err != nil {
			return nil, err
		}
		out = append(out, extra...)
	}
	rows, err := q.QueryContext(ctx, "SELECT lo,hi FROM resource_hold WHERE family=6")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var lo, hi []byte
		if err = rows.Scan(&lo, &hi); err != nil {
			return nil, err
		}
		a, _ := netip.AddrFromSlice(lo)
		b, _ := netip.AddrFromSlice(hi)
		if !validIPv6(a) || !validIPv6(b) || b.Less(a) {
			return nil, errors.New("invalid DHCPv6 resource hold")
		}
		out = append(out, v6alloc.Range{Lo: a, Hi: b})
	}
	return out, rows.Err()
}

const staticSQL = `SELECT ip_address,128 FROM ipam_addresses WHERE status!='available' AND instr(ip_address,':')>0`

// A PD reservation is an entire delegated block, not just its base IP.
func (s *SQLStore) controlRanges(ctx context.Context, scope, kind, key string) ([]v6alloc.Range, error) {
	out, err := readRanges(ctx, s.control, staticSQL)
	if err != nil {
		return nil, err
	}
	rows, err := s.control.QueryContext(ctx, `SELECT scope_id,identity_type,client_key,ip_address FROM dhcp_reservation_identity
 WHERE enabled=1 AND identity_type IN ('duid_iaid_na','duid_iaid_pd')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, typ, client, raw string
		if err = rows.Scan(&id, &typ, &client, &raw); err != nil {
			return nil, err
		}
		if id == scope && typ == "duid_iaid_"+kind && key == client {
			continue
		}
		bits := 128
		if typ == "duid_iaid_pd" {
			a, err := netip.ParseAddr(raw)
			if err != nil {
				return nil, err
			}
			bits = 0
			for _, p := range s.allPools {
				if p.ScopeID == id && p.Kind == v6pool.KindPrefixDelegation && !a.Less(p.Start) && !p.End.Less(a) {
					bits = p.Delegated
					break
				}
			}
			if bits == 0 {
				return nil, fmt.Errorf("unresolvable IPv6 prefix reservation in scope %s", id)
			}
		}
		r, err := resourceRange(raw, bits)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *SQLStore) takenRanges() ([]v6alloc.Range, error) {
	ctx := context.Background()
	out, err := DataPlaneClaims(ctx, s.DB)
	if err != nil {
		return nil, err
	}
	extra, err := s.controlRanges(ctx, "", "", "")
	if err != nil {
		return nil, err
	}
	return append(out, extra...), nil
}
