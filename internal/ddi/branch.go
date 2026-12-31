// Package ddi implements read models spanning IPAM, DHCP and DNS. Writers
// and authorization remain with the owning services.
package ddi

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"sort"
	"strings"

	"github.com/jincaiw/GoDDI/internal/ipam/subnet"
	"github.com/miekg/dns"
)

var ErrInvalidPlan = errors.New("invalid branch plan")
var ErrStale = errors.New("the reviewed inputs changed")

type BranchInput struct {
	Name         string   `json:"name"`
	Space        string   `json:"space_id"`
	Site         string   `json:"site_id"`
	VLAN         int      `json:"vlan"`
	CIDR         string   `json:"cidr"`
	Gateway      string   `json:"gateway"`
	Exclusions   []string `json:"exclusions"`
	Start        string   `json:"start_ip"`
	End          string   `json:"end_ip"`
	DNS          []string `json:"dns"`
	Domain       string   `json:"domain"`
	LeaseSeconds int      `json:"lease_seconds"`
	View         string   `json:"view_id"`
	SkipIPAM     bool     `json:"skip_ipam"`
	SkipPool     bool     `json:"skip_pool"`
	SkipOptions  bool     `json:"skip_options"`
	SkipReverse  bool     `json:"skip_reverse"`
}

type BranchPlan struct {
	Input     BranchInput `json:"input"`
	Digest    string      `json:"digest"`
	Subnet    string      `json:"subnet"`
	Pool      string      `json:"pool"`
	Start     string      `json:"start_ip"`
	End       string      `json:"end_ip"`
	Reverse   string      `json:"reverse"`
	Zone      string      `json:"zone"`
	Conflicts []string    `json:"conflicts"`
}
type span struct{ lo, hi uint64 }

func v4(s string) (uint64, error) {
	ip, err := netip.ParseAddr(strings.TrimSpace(s))
	if err != nil || !ip.Is4() {
		return 0, ErrInvalidPlan
	}
	b := ip.As4()
	return uint64(binary.BigEndian.Uint32(b[:])), nil
}
func fromV4(v uint64) string {
	var buf [4]byte
	binary.BigEndian.PutUint32(buf[:], uint32(v))
	return netip.AddrFrom4(buf).String()
}
func parseSpan(first, last string) (span, error) {
	a, e1 := v4(first)
	b, e2 := v4(last)
	if e1 != nil || e2 != nil || a > b {
		return span{}, ErrInvalidPlan
	}
	return span{a, b}, nil
}
func (r span) contains(v span) bool { return v.lo >= r.lo && v.hi <= r.hi }
func (r span) overlaps(v span) bool { return r.lo <= v.hi && v.lo <= r.hi }

// Subtract intervals without expanding the address range, even for /8s.
// A scope supports one contiguous pool. Prefer the largest free run, then
// the lowest address for deterministic previews.
func largestRun(usable span, excluded []span) (span, bool) {
	sort.Slice(excluded, func(i, j int) bool { return excluded[i].lo < excluded[j].lo })
	best := span{}
	var size uint64
	cursor := usable.lo
	consider := func(end uint64) {
		if end > cursor && end-cursor > size {
			best = span{cursor, end - 1}
			size = end - cursor
		}
	}
	for _, cut := range excluded {
		if !cut.overlaps(usable) {
			continue
		}
		consider(cut.lo)
		cursor = max(cursor, cut.hi+1)
	}
	consider(usable.hi + 1)
	return best, size > 0
}

func (b BranchInput) validate() (netip.Prefix, span, []span, error) {
	prefix, err := netip.ParsePrefix(b.CIDR)
	fail := func() (netip.Prefix, span, []span, error) { return netip.Prefix{}, span{}, nil, ErrInvalidPlan }
	if err != nil || !prefix.Addr().Is4() || prefix != prefix.Masked() || b.Space == "" || strings.TrimSpace(b.Name) == "" || len(b.Name) > 128 || b.VLAN < 0 || b.VLAN > 4094 || len(b.Exclusions) > 128 || len(b.DNS) > 8 {
		return fail()
	}
	if b.SkipIPAM && b.SkipPool && b.SkipReverse {
		return fail()
	}
	if !b.SkipPool && !b.SkipOptions {
		if b.LeaseSeconds < 60 || b.LeaseSeconds > 31536000 {
			return fail()
		}
		if _, ok := dns.IsDomainName(b.Domain); b.Domain != "" && !ok {
			return fail()
		}
		for _, server := range b.DNS {
			if _, err := v4(server); err != nil {
				return fail()
			}
		}
	}
	lo, hi, err := subnet.UsableHostRange(b.CIDR)
	if err != nil {
		return fail()
	}
	usable, err := parseSpan(lo, hi)
	if err != nil {
		return fail()
	}
	blocked := []span{}
	if b.Gateway != "" {
		gateway, err := parseSpan(b.Gateway, b.Gateway)
		if err != nil || !usable.contains(gateway) {
			return fail()
		}
		blocked = append(blocked, gateway)
	}
	for _, item := range b.Exclusions {
		start, end, both := strings.Cut(item, "-")
		if !both {
			end = start
		}
		excluded, err := parseSpan(start, end)
		if err != nil || !usable.contains(excluded) {
			return fail()
		}
		blocked = append(blocked, excluded)
	}
	return prefix, usable, blocked, nil
}

func (p *BranchPlan) issue(code string) {
	for _, old := range p.Conflicts {
		if old == code {
			return
		}
	}
	p.Conflicts = append(p.Conflicts, code)
}

func branchContext(ctx context.Context, tx *sql.Tx, b BranchInput) (string, error) {
	var assigned, stamp string
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(site_id,''),revision||'/'||updated_at FROM ipam_spaces WHERE id=? AND lifecycle_state='active'`, b.Space).Scan(&assigned, &stamp)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrInvalidPlan
	}
	if err != nil {
		return "", err
	}
	if b.Site != "" {
		var revision string
		err = tx.QueryRowContext(ctx, `SELECT revision FROM ipam_sites WHERE id=? AND (?='' OR ?=id OR EXISTS(SELECT 1 FROM ipam_space_sites WHERE space_id=? AND site_id=?))`, b.Site, assigned, assigned, b.Space, b.Site).Scan(&revision)
		if errors.Is(err, sql.ErrNoRows) {
			return "", ErrInvalidPlan
		}
		if err != nil {
			return "", err
		}
		stamp += "/" + revision
	}
	if b.VLAN != 0 {
		var revision, site string
		err = tx.QueryRowContext(ctx, `SELECT revision,site_id FROM ipam_vlans WHERE space_id=? AND number=?`, b.Space, b.VLAN).Scan(&revision, &site)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (site != b.Site || b.Site == "") {
			return "", ErrInvalidPlan
		}
		if err != nil {
			return "", err
		}
		stamp += "/" + revision
	}
	if b.View != "" && !b.SkipReverse {
		var revision string
		err = tx.QueryRowContext(ctx, "SELECT revision FROM dns_views WHERE id=?", b.View).Scan(&revision)
		if errors.Is(err, sql.ErrNoRows) {
			return "", ErrInvalidPlan
		}
		if err != nil {
			return "", err
		}
		stamp += "/" + revision
	}
	return stamp, nil
}

func (p *BranchPlan) existing(ctx context.Context, tx *sql.Tx, prefix netip.Prefix, usable span, blocked *[]span, stamp *strings.Builder) error {
	rows, err := tx.QueryContext(ctx, `SELECT id,cidr,lifecycle_state,COALESCE(vlan_id,0),updated_at FROM ipam_subnets WHERE space_id=? AND kind='SUBNET' ORDER BY id`, p.Input.Space)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, cidr, state, updated string
		var vlan int
		if err := rows.Scan(&id, &cidr, &state, &vlan, &updated); err != nil {
			return err
		}
		other, err := netip.ParsePrefix(cidr)
		if err != nil {
			return err
		}
		if !other.Overlaps(prefix) {
			continue
		}
		fmt.Fprintln(stamp, id, cidr, state, vlan, updated)
		if prefix == other && state == "active" && (p.Input.VLAN == 0 || vlan == p.Input.VLAN) {
			p.Subnet = "existing"
		} else {
			p.issue("overlap")
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if p.Input.SkipIPAM {
		p.Subnet = "skip"
	}
	if p.Input.SkipPool {
		p.Pool = "skip"
		return nil
	}
	facts, err := tx.QueryContext(ctx, `SELECT id,ip_address,status,updated_at FROM ipam_addresses WHERE space_id=? AND status!='available'
 UNION ALL SELECT id,ip_address,'reservation',updated_at FROM dhcp_reservations WHERE enabled=1 ORDER BY id`, p.Input.Space)
	if err != nil {
		return err
	}
	defer facts.Close()
	for facts.Next() {
		var id, ip, status, updated string
		if err := facts.Scan(&id, &ip, &status, &updated); err != nil {
			return err
		}
		addr, err := netip.ParseAddr(ip)
		if err != nil {
			return err
		}
		if !prefix.Contains(addr) {
			continue
		}
		fmt.Fprintln(stamp, id, ip, status, updated)
		if status == "dhcp" {
			continue
		}
		cut, err := parseSpan(ip, ip)
		if err != nil {
			return err
		}
		*blocked = append(*blocked, cut)
		if ip == p.Input.Gateway && status != "gateway" {
			p.issue("gateway")
		}
	}
	if err := facts.Err(); err != nil {
		return err
	}
	pool, ok := largestRun(usable, *blocked)
	if p.Input.Start != "" || p.Input.End != "" {
		pool, err = parseSpan(p.Input.Start, p.Input.End)
		if err != nil || !usable.contains(pool) {
			return ErrInvalidPlan
		}
		ok = true
		for _, other := range *blocked {
			if pool.overlaps(other) {
				ok = false
				break
			}
		}
	}
	if !ok {
		p.issue("no_pool")
		p.Pool = "review"
		return nil
	}
	p.Start, p.End = fromV4(pool.lo), fromV4(pool.hi)
	scopes, err := tx.QueryContext(ctx, `SELECT id,subnet,start_ip,end_ip,updated_at,enabled FROM dhcp_scopes ORDER BY id`)
	if err != nil {
		return err
	}
	defer scopes.Close()
	for scopes.Next() {
		var id, cidr, lo, hi, updated string
		var enabled bool
		if err := scopes.Scan(&id, &cidr, &lo, &hi, &updated, &enabled); err != nil {
			return err
		}
		other, err := parseSpan(lo, hi)
		if err != nil {
			return err
		}
		if !usable.overlaps(other) && cidr != p.Input.CIDR {
			continue
		}
		fmt.Fprintln(stamp, id, cidr, lo, hi, updated, enabled)
		if other == pool && cidr == p.Input.CIDR && enabled {
			p.Pool = "existing"
		} else if other.overlaps(pool) || cidr == p.Input.CIDR {
			p.issue("scope")
			p.Pool = "review"
		}
	}
	return scopes.Err()
}

func PreviewBranch(ctx context.Context, db *sql.DB, b BranchInput, reviewed string) (*BranchPlan, error) {
	prefix, usable, blocked, err := b.validate()
	if err != nil {
		return nil, err
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	base, err := branchContext(ctx, tx, b)
	if err != nil {
		return nil, err
	}
	stamp := &strings.Builder{}
	stamp.WriteString(base)
	p := &BranchPlan{Input: b, Subnet: "create", Pool: "create", Reverse: "create", Conflicts: []string{}}
	if err := p.existing(ctx, tx, prefix, usable, &blocked, stamp); err != nil {
		return nil, err
	}
	switch {
	case b.SkipReverse:
		p.Reverse = "skip"
	case !subnet.ReverseZoneBoundary(b.CIDR) || prefix.Bits() < 8:
		p.Reverse = "review"
		p.issue("delegation")
	default:
		names := subnet.ReverseZoneCandidates(b.CIDR)
		if len(names) == 0 {
			return nil, ErrInvalidPlan
		}
		p.Zone = names[0]
		var count int
		var serial string
		// No record content or ACL-restricted zone identifiers are exposed.
		err = tx.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(MAX(serial),0) FROM dns_zones
        WHERE lower(rtrim(name,'.'))=? AND COALESCE(view_id,'')=?`, p.Zone, b.View).Scan(&count, &serial)
		if err != nil {
			return nil, err
		}
		if count > 0 {
			p.Reverse = "review"
			p.issue("zone")
			stamp.WriteString(serial)
		}
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	hash := sha256.New()
	hash.Write(raw)
	hash.Write([]byte(stamp.String()))
	p.Digest = hex.EncodeToString(hash.Sum(nil))
	if reviewed != "" && reviewed != p.Digest {
		return nil, ErrStale
	}
	return p, nil
}
