package configdraft

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"time"

	"github.com/jincaiw/GoDDI/internal/dhcp/leasepolicy"
	"github.com/jincaiw/GoDDI/internal/ipam/subnet"
)

var ErrImpactUnknown = errors.New("cannot determine the affected address range")

// ScopeImpact always refers to a single draft cut. Do not substitute fleet
// totals if the live lease database or the address-space binding is missing.
type ScopeImpact struct {
	ID           string         `json:"draft_id"`
	Scope        string         `json:"scope_id"`
	Space        string         `json:"space_id"`
	Version      int64          `json:"version"`
	Digest       string         `json:"digest"`
	At           time.Time      `json:"at"`
	Before       string         `json:"before"`
	After        string         `json:"after"`
	Active       int64          `json:"active"`
	Held         int64          `json:"held"`
	Quarantined  int64          `json:"quarantined"`
	Offers       int64          `json:"offers"`
	Reservations int64          `json:"reservations"`
	Blocked      bool           `json:"blocked"`
	Truncated    bool           `json:"truncated"`
	Objects      []ImpactObject `json:"objects"`
}

type ImpactObject struct {
	ID     string `json:"id"`
	IP     string `json:"ip"`
	Kind   string `json:"kind"`
	Reason string `json:"reason"`
}

type interval struct{ lo, hi netip.Addr }

func (r interval) contains(ip netip.Addr) bool { return ip.Compare(r.lo) >= 0 && ip.Compare(r.hi) <= 0 }
func (r interval) overlaps(lo, hi netip.Addr) bool {
	return r.lo.Compare(hi) <= 0 && lo.Compare(r.hi) <= 0
}
func (r interval) String() string { return r.lo.String() + " – " + r.hi.String() }
func parseBounds(lo, hi, cidr string) (interval, error) {
	start, e1 := netip.ParseAddr(lo)
	end, e2 := netip.ParseAddr(hi)
	prefix, e3 := netip.ParsePrefix(cidr)
	if e1 != nil || e2 != nil || e3 != nil || !start.Is4() || !end.Is4() || start.Compare(end) > 0 || !prefix.Contains(start) || !prefix.Contains(end) {
		return interval{}, ErrImpactUnknown
	}
	return interval{start, end}, nil
}

type scopeCut struct {
	SubnetID string `json:"subnetId"`
	Subnet   string `json:"subnet"`
	Start    string `json:"start_ip"`
	End      string `json:"end_ip"`
	StartIP  string `json:"startIp"`
	EndIP    string `json:"endIp"`
	Enabled  *bool  `json:"enabled"`
}

func decodeCut(raw []byte) (scopeCut, error) {
	var c scopeCut
	raw = bytes.TrimSpace(raw)
	if len(raw) > 0 && raw[0] == '[' {
		var parts []json.RawMessage
		if err := json.Unmarshal(raw, &parts); err != nil || len(parts) != 1 {
			return c, ErrImpactUnknown
		}
		raw = parts[0]
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return c, ErrImpactUnknown
	}
	if c.Start == "" {
		c.Start = c.StartIP
	}
	if c.End == "" {
		c.End = c.EndIP
	}
	if (c.Start == "") != (c.End == "") {
		return c, ErrImpactUnknown
	}
	return c, nil
}

func (s *Service) scopeBounds(ctx context.Context, d *Draft) (old, next interval, space string, enabled bool, err error) {
	c, err := decodeCut(d.Content)
	if err != nil {
		return
	}
	var cidr, start, end string
	err = s.db.QueryRowContext(ctx, "SELECT subnet,start_ip,end_ip,enabled FROM dhcp_scopes WHERE id=?", d.ResourceID).Scan(&cidr, &start, &end, &enabled)
	if err != nil {
		return
	}
	old, err = parseBounds(start, end, cidr)
	if err != nil {
		return
	}
	// A CIDR alone must not pick one of two distinct address spaces. Where
	// a draft names a subnet explicitly the old and new mappings must agree.
	var matches int
	err = s.db.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(MIN(s.space_id),'') FROM ipam_subnets s
 JOIN ipam_spaces sp ON sp.id=s.space_id WHERE s.cidr=? AND s.kind='SUBNET' AND s.lifecycle_state='active' AND sp.lifecycle_state='active'`, cidr).Scan(&matches, &space)
	if err != nil {
		return
	}
	if matches != 1 || space == "" {
		err = ErrImpactUnknown
		return
	}
	if c.SubnetID != "" {
		var target, targetSpace string
		err = s.db.QueryRowContext(ctx, `SELECT cidr,space_id FROM ipam_subnets WHERE id=? AND kind='SUBNET' AND lifecycle_state='active'`, c.SubnetID).Scan(&target, &targetSpace)
		if err != nil {
			return
		}
		if targetSpace != space || c.Subnet != "" && c.Subnet != target {
			err = ErrImpactUnknown
			return
		}
		c.Subnet = target
	}
	if c.Subnet != cidr {
		err = ErrImpactUnknown
		return
	}
	if c.Start == "" {
		if c.SubnetID == "" {
			err = ErrImpactUnknown
			return
		}
		c.Start, c.End, err = subnet.UsableHostRange(c.Subnet)
		if err != nil {
			return
		}
	}
	if c.Enabled != nil {
		enabled = *c.Enabled
	}
	next, err = parseBounds(c.Start, c.End, c.Subnet)
	return
}

func (i *ScopeImpact) add(o ImpactObject) {
	switch o.Kind {
	case "active":
		i.Active++
	case "offered":
		i.Offers++
	case "conflict":
		i.Quarantined++
	case "hold":
		i.Held++
	case "reservation":
		i.Reservations++
	}
	i.Blocked = true
	if len(i.Objects) < 100 {
		i.Objects = append(i.Objects, o)
	} else {
		i.Truncated = true
	}
}

// ScopeImpactFor intersects the previous and proposed scope with lease and
// reservation identities and address-space-bound hold ranges. A renamed pool
// in a different space with the same numeric addresses never leaks in.
func (s *Service) ScopeImpactFor(ctx context.Context, live *sql.DB, d *Draft) (*ScopeImpact, error) {
	if live == nil || d == nil || d.ResourceType != "dhcp_scope" {
		return nil, ErrImpactUnknown
	}
	old, next, space, enabled, err := s.scopeBounds(ctx, d)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrImpactUnknown, err)
	}
	report := &ScopeImpact{ID: d.ID, Scope: d.ResourceID, Space: space, Version: d.Version, Digest: d.ContentHash, At: time.Now().UTC(), Before: old.String(), After: next.String(), Objects: []ImpactObject{}}
	add := func(id, raw, kind string) error {
		ip, err := netip.ParseAddr(raw)
		if err != nil || !ip.Is4() {
			return ErrImpactUnknown
		}
		if !old.contains(ip) && !next.contains(ip) {
			return nil
		}
		reason := "in_pool"
		if !enabled {
			reason = "disabled"
		} else if !next.contains(ip) {
			reason = "removed"
		} else if !old.contains(ip) {
			reason = "added"
		}
		report.add(ImpactObject{id, raw, kind, reason})
		return nil
	}
	reservations, err := s.db.QueryContext(ctx, "SELECT id,ip_address FROM dhcp_reservations WHERE scope_id=? AND enabled=1 ORDER BY ip_address,id", d.ResourceID)
	if err != nil {
		return nil, err
	}
	defer reservations.Close()
	for reservations.Next() {
		var id, ip string
		if err := reservations.Scan(&id, &ip); err != nil {
			return nil, err
		}
		if err := add(id, ip, "reservation"); err != nil {
			return nil, err
		}
	}
	if err := reservations.Err(); err != nil {
		return nil, err
	}
	tx, err := live.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `SELECT id,ip_address,status,`+leasepolicy.LiveSQL+`
 FROM dhcp_leases WHERE scope_id=? AND status IN ('active','offered','conflict') ORDER BY ip_address,id`, d.ResourceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, ip, kind string
		var valid bool
		if err := rows.Scan(&id, &ip, &kind, &valid); err != nil {
			return nil, err
		}
		if valid {
			if err := add(id, ip, kind); err != nil {
				return nil, err
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	holds, err := tx.QueryContext(ctx, `SELECT hold_id,lo,hi FROM resource_hold WHERE family=4 AND space_id=?
 AND ((lo<=? AND hi>=?) OR (lo<=? AND hi>=?)) ORDER BY lo,hold_id`, space, old.hi.AsSlice(), old.lo.AsSlice(), next.hi.AsSlice(), next.lo.AsSlice())
	if err != nil {
		return nil, err
	}
	defer holds.Close()
	for holds.Next() {
		var id string
		var a, b []byte
		if err := holds.Scan(&id, &a, &b); err != nil {
			return nil, err
		}
		lo, ok1 := netip.AddrFromSlice(a)
		hi, ok2 := netip.AddrFromSlice(b)
		if !ok1 || !ok2 || !lo.Is4() || !hi.Is4() || lo.Compare(hi) > 0 {
			return nil, ErrImpactUnknown
		}
		if old.overlaps(lo, hi) || next.overlaps(lo, hi) {
			report.add(ImpactObject{id, interval{lo, hi}.String(), "hold", "overlap"})
		}
	}
	if err := holds.Err(); err != nil {
		return nil, err
	}
	return report, nil
}
