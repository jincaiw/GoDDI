package server6

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jincaiw/GoDDI/internal/dhcp/v6alloc"
	"github.com/jincaiw/GoDDI/internal/dhcp/v6pool"
)

var ErrAddressHeld = errors.New("dhcpv6: address already held by another binding")

func iaNumber(iaid [4]byte) uint32 { return binary.BigEndian.Uint32(iaid[:]) }
func clientIdentity(duid []byte, iaid [4]byte) string {
	return hex.EncodeToString(duid) + hex.EncodeToString(iaid[:])
}

func (s *SQLStore) poolFor(kind string, addr netip.Addr, bits int) *v6pool.Pool {
	if !validIPv6(addr) {
		return nil
	}
	for i := range s.pools {
		p := &s.pools[i]
		if addr.Less(p.Start) || p.End.Less(addr) || excludedBy(addr, *p) {
			continue
		}
		if (kind == "na" && p.Kind == v6pool.KindAddress && bits == 128) ||
			(kind == "pd" && p.Kind == v6pool.KindPrefixDelegation && bits == p.Delegated && netip.PrefixFrom(addr, bits).Masked().Addr() == addr) {
			return p
		}
	}
	return nil
}

type activeBinding struct {
	id    string
	pool  *v6pool.Pool
	value Binding
}

// The pool, scope, IA type and client identity must all match. Before
// migration 032 the scope was always the literal "v6". Only recover that
// legacy row if its resource still belongs to a unique configured pool.
func (s *SQLStore) active(ctx context.Context, q rangeReader, duid []byte, iaid [4]byte, kind string) (*activeBinding, error) {
	rows, err := q.QueryContext(ctx, `SELECT id,scope_id,pool_id,address,prefix_len FROM dhcp_v6_bindings
 WHERE duid=? AND iaid=? AND ia_kind=? AND status='active' AND datetime(valid_end)>datetime('now')`,
		strings.ToUpper(hex.EncodeToString(duid)), iaNumber(iaid), kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var found *activeBinding
	for rows.Next() {
		var id, scope, pool, ip string
		var bits int
		if err = rows.Scan(&id, &scope, &pool, &ip, &bits); err != nil {
			return nil, err
		}
		addr, err := netip.ParseAddr(ip)
		if err != nil {
			return nil, err
		}
		p := s.poolFor(kind, addr, bits)
		if p == nil || (pool != "" && pool != p.ID) || (scope != p.ScopeID && !(scope == "v6" && pool == "")) {
			continue
		}
		if found != nil {
			return nil, errors.New("ambiguous DHCPv6 identity")
		}
		found = &activeBinding{id: id, pool: p, value: Binding{Address: net.IP(addr.AsSlice()), PrefixLen: bits, DUID: duid, IAID: iaid, Kind: kind}}
	}
	return found, rows.Err()
}

func (s *SQLStore) reservation(ctx context.Context, duid []byte, iaid [4]byte, kind string) (*Binding, error) {
	var found *Binding
	seen := map[string]bool{}
	for _, p := range s.pools {
		if (kind == "na") != (p.Kind == v6pool.KindAddress) || seen[p.ScopeID] {
			continue
		}
		seen[p.ScopeID] = true
		var raw string
		err := s.control.QueryRowContext(ctx, `SELECT ip_address FROM dhcp_reservation_identity
  WHERE scope_id=? AND identity_type=? AND client_key=? AND enabled=1`, p.ScopeID, "duid_iaid_"+kind, clientIdentity(duid, iaid)).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		addr, err := netip.ParseAddr(raw)
		if err != nil {
			return nil, err
		}
		var match *v6pool.Pool
		for _, candidate := range s.pools {
			if candidate.ScopeID != p.ScopeID || addr.Less(candidate.Start) || candidate.End.Less(addr) {
				continue
			}
			bits := 128
			if kind == "pd" {
				bits = candidate.Delegated
			}
			match = s.poolFor(kind, addr, bits)
			if match != nil {
				break
			}
		}
		if match == nil || found != nil {
			return nil, errors.New("unavailable or ambiguous IPv6 reservation")
		}
		bits := 128
		if kind == "pd" {
			bits = match.Delegated
		}
		found = &Binding{Address: net.IP(addr.AsSlice()), PrefixLen: bits, DUID: duid, IAID: iaid, Kind: kind}
	}
	return found, nil
}

func (s *SQLStore) Lookup(duid []byte, iaid [4]byte, kind string) (*Binding, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	b, err := s.active(ctx, s.DB, duid, iaid, kind)
	if err != nil {
		return nil, err
	}
	if b != nil {
		return &b.value, nil
	}
	return s.reservation(ctx, duid, iaid, kind)
}

func (s *SQLStore) Held(duid []byte, iaid [4]byte, kind string) (*Binding, error) {
	return s.Lookup(duid, iaid, kind)
}

func overlaps(r v6alloc.Range, others []v6alloc.Range) bool {
	for _, other := range others {
		if !other.Hi.Less(r.Lo) && !r.Hi.Less(other.Lo) {
			return true
		}
	}
	return false
}

// Commit serializes the final range check with the write. The address index
// alone cannot detect a narrower allocation inside the tail of an IA_PD.
func (s *SQLStore) Commit(b Binding) error {
	if len(b.DUID) == 0 || b.Valid < time.Second || b.Preferred < 0 || b.Preferred > b.Valid {
		return errors.New("invalid DHCPv6 binding or lifetime")
	}
	r, err := resourceRange(b.Address.String(), b.PrefixLen)
	if err != nil {
		return err
	}
	pool := s.poolFor(b.Kind, r.Lo, b.PrefixLen)
	if pool == nil {
		return ErrNoPool
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	pinned, err := s.reservation(ctx, b.DUID, b.IAID, b.Kind)
	if err != nil {
		return err
	}
	if pinned != nil && (!pinned.Address.Equal(b.Address) || pinned.PrefixLen != b.PrefixLen) {
		return ErrAddressHeld
	}
	fixed, err := s.controlRanges(ctx, pool.ScopeID, b.Kind, clientIdentity(b.DUID, b.IAID))
	if err != nil {
		return err
	}
	if overlaps(r, fixed) {
		return ErrAddressHeld
	}

	conn, err := s.DB.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err = conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	defer func() { _, _ = conn.ExecContext(context.Background(), "ROLLBACK") }()
	// Expiry in the same transaction also handles restart before the next sweep.
	if _, err = conn.ExecContext(ctx, `UPDATE dhcp_v6_bindings SET status='expired',changed_at=datetime('now'),generation=generation+1
 WHERE status IN ('active','offered','conflict') AND datetime(valid_end)<=datetime('now')`); err != nil {
		return err
	}
	held, err := s.active(ctx, conn, b.DUID, b.IAID, b.Kind)
	if err != nil {
		return err
	}
	var renew string
	if held != nil {
		if held.pool.ID != pool.ID || held.value.PrefixLen != b.PrefixLen || !held.value.Address.Equal(b.Address) {
			return ErrAddressHeld
		}
		renew = held.id
	}
	occupied, err := liveRanges(ctx, conn, renew)
	if err != nil {
		return err
	}
	if overlaps(r, occupied) {
		return ErrAddressHeld
	}
	valid, preferred := int64(b.Valid/time.Second), int64(b.Preferred/time.Second)
	if held == nil {
		_, err = conn.ExecContext(ctx, `INSERT INTO dhcp_v6_bindings
  (id,scope_id,pool_id,address,prefix_len,duid,iaid,ia_kind,lease_start,valid_end,preferred_end,status,generation,changed_at)
  VALUES(?,?,?,?,?,?,?,?,datetime('now'),datetime('now','+'||?||' seconds'),datetime('now','+'||?||' seconds'),'active',1,datetime('now'))`,
			uuid.NewString(), pool.ScopeID, pool.ID, r.Lo.String(), b.PrefixLen, strings.ToUpper(hex.EncodeToString(b.DUID)), iaNumber(b.IAID), b.Kind, valid, preferred)
	} else {
		_, err = conn.ExecContext(ctx, `UPDATE dhcp_v6_bindings SET scope_id=?,pool_id=?,valid_end=datetime('now','+'||?||' seconds'),
   preferred_end=datetime('now','+'||?||' seconds'),changed_at=datetime('now'),generation=generation+1 WHERE id=? AND status='active'`, pool.ScopeID, pool.ID, valid, preferred, renew)
	}
	if err != nil {
		return fmt.Errorf("commit IPv6 binding: %w", err)
	}
	_, err = conn.ExecContext(ctx, "COMMIT")
	return err
}

func (s *SQLStore) Release(duid []byte, iaid [4]byte, kind string) error {
	return s.finish(duid, iaid, kind, "released")
}

func (s *SQLStore) Decline(duid []byte, iaid [4]byte, kind string) error {
	return s.finish(duid, iaid, kind, "conflict")
}

// Each new lease has its own durable ID. A late release can never match a
// different lifecycle after the active row has been selected.
func (s *SQLStore) finish(duid []byte, iaid [4]byte, kind, status string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	b, err := s.active(ctx, s.DB, duid, iaid, kind)
	if err != nil || b == nil {
		return err
	}
	_, err = s.DB.ExecContext(ctx, `UPDATE dhcp_v6_bindings SET status=?,generation=generation+1,changed_at=datetime('now'),
 valid_end=CASE WHEN ?='conflict' THEN datetime('now','+3600 seconds') ELSE valid_end END WHERE id=? AND status='active'`, status, status, b.id)
	return err
}
