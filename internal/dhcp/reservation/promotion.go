package reservation

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jincaiw/GoDDI/internal/dhcp/lease"
	"github.com/jincaiw/GoDDI/internal/dhcp/leasepolicy"
	"github.com/jincaiw/GoDDI/internal/ipam/address"
)

var ErrBindingChanged = errors.New("binding or scope changed; preview again")

// Promotion never releases the lease or writes DNS. The digest binds the
// review to one generation and the exact configuration seen by the operator.
type Promotion struct {
	Lease         lease.Lease `json:"lease"`
	Digest        string      `json:"digest"`
	State         string      `json:"state"`
	ReservationID string      `json:"reservation_id,omitempty"`
	Domain        string      `json:"domain,omitempty"`
}

type bindingScope struct {
	Name, Subnet, Start, End, Domain string
	Enabled                          bool
}

func scopeForBinding(ctx context.Context, conn *sql.Conn, scopeID string) (s bindingScope, err error) {
	err = conn.QueryRowContext(ctx, `SELECT name,subnet,start_ip,end_ip,COALESCE(domain_name,''),enabled FROM dhcp_scopes WHERE id=?`, scopeID).Scan(&s.Name, &s.Subnet, &s.Start, &s.End, &s.Domain, &s.Enabled)
	return
}

// Acquire the control lock first. Only a commit request reserves the SQLite
// writer on the owning lease store. No external calls are made under either
// lock, and no lease data is mutated. SQLite WAL readers remain unblocked.
func holdWriter(ctx context.Context, conn *sql.Conn) (func(), error) {
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return nil, err
	}
	return func() { _, _ = conn.ExecContext(context.Background(), "ROLLBACK") }, nil
}

// OpenLeaseSnapshot pins a consistent lease view until the control decision
// finishes. A commit also reserves the writer without executing any lease DML.
// Take the control transaction first and release this view after its commit.
// The lease transaction is always rolled back, including on HTTP cancellation.
func OpenLeaseSnapshot(ctx context.Context, db *sql.DB, commit bool) (*sql.Conn, func(), error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, nil, err
	}
	begin := "BEGIN"
	if commit {
		begin = "BEGIN IMMEDIATE"
	}
	if _, err = conn.ExecContext(ctx, begin); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	return conn, func() {
		if _, err := conn.ExecContext(context.Background(), "ROLLBACK"); err != nil {
			// Never return a connection with uncertain transaction state to the pool.
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
		_ = conn.Close()
	}, nil
}

func (m *Manager) Promote(ctx context.Context, live *sql.DB, id, reviewed string) (*Promotion, error) {
	if live == nil || id == "" {
		return nil, ErrBindingChanged
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	control, err := m.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer control.Close()
	if reviewed != "" {
		undo, err := holdWriter(ctx, control)
		if err != nil {
			return nil, err
		}
		defer undo()
	}
	current := control
	if live != m.db {
		var release func()
		current, release, err = OpenLeaseSnapshot(ctx, live, reviewed != "")
		if err != nil {
			return nil, err
		}
		defer release()
	}
	p := &Promotion{State: "ready"}
	l := &p.Lease
	err = current.QueryRowContext(ctx, `SELECT id,scope_id,ip_address,mac_address,COALESCE(hostname,''),COALESCE(client_id,''),lease_start,lease_end,status,generation
 FROM dhcp_leases WHERE id=? AND status='active' AND `+leasepolicy.LiveSQL, id).Scan(&l.ID, &l.ScopeID, &l.IPAddress, &l.MACAddress, &l.Hostname, &l.ClientID, &l.LeaseStart, &l.LeaseEnd, &l.Status, &l.Generation)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrBindingChanged
	}
	if err != nil {
		return nil, err
	}
	mac, err := net.ParseMAC(l.MACAddress)
	ip := net.ParseIP(l.IPAddress)
	if err != nil || len(mac) != 6 || mac[0]&1 != 0 || mac.String() == "00:00:00:00:00:00" || ip.To4() == nil || l.ScopeID == "" {
		return nil, ErrBindingChanged
	}
	var clientKey string
	if l.ClientID != "" {
		ident, err := NewIdentity(IdentityClientID, l.ClientID)
		if err != nil {
			return nil, ErrBindingChanged
		}
		clientKey = ident.Key
	}
	sc, err := scopeForBinding(ctx, control, l.ScopeID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrBindingChanged
	}
	if err != nil {
		return nil, err
	}
	inUse, err := scopeForBinding(ctx, current, l.ScopeID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrBindingChanged
	}
	if err != nil {
		return nil, err
	}
	_, subnet, err := net.ParseCIDR(sc.Subnet)
	if err != nil || sc != inUse || !sc.Enabled || !subnet.Contains(ip) || !ipInRangeInclusive(ip, net.ParseIP(sc.Start), net.ParseIP(sc.End)) {
		return nil, ErrBindingChanged
	}
	l.ScopeName = sc.Name
	p.Domain = sc.Domain
	bytes, err := json.Marshal([]any{l, sc})
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(bytes)
	p.Digest = hex.EncodeToString(sum[:])
	if reviewed != "" && reviewed != p.Digest {
		return nil, ErrBindingChanged
	}
	var other bool
	err = current.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM dhcp_leases WHERE id<>? AND scope_id=? AND status IN ('active','offered','conflict')
 AND `+leasepolicy.PossiblyLiveSQL+` AND (ip_address=? OR lower(mac_address)=? OR (?<>'' AND lower(client_id)=?)))`, id, l.ScopeID, l.IPAddress, mac.String(), clientKey, clientKey).Scan(&other)
	if err != nil {
		return nil, err
	}
	if other {
		return nil, ErrBindingChanged
	}
	rows, err := control.QueryContext(ctx, `SELECT status FROM ipam_addresses WHERE ip_address=?`, l.IPAddress)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var status address.Status
		if err := rows.Scan(&status); err != nil {
			rows.Close()
			return nil, err
		}
		if address.IsFenced(status) {
			p.State = "conflict"
		}
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	existing, err := control.QueryContext(ctx, `SELECT r.id,r.scope_id,r.ip_address,r.mac_address,r.enabled,COALESCE(i.client_key,'')
  FROM dhcp_reservations r LEFT JOIN dhcp_reservation_identity i ON i.reservation_id=r.id
  WHERE lower(replace(replace(replace(r.mac_address,':',''),'-',''),'.',''))=? OR (r.scope_id=? AND r.ip_address=?)`,
		strings.ReplaceAll(mac.String(), ":", ""), l.ScopeID, l.IPAddress)
	if err != nil {
		return nil, err
	}
	for existing.Next() {
		var rid, scope, addr, hw, key string
		var enabled bool
		if err := existing.Scan(&rid, &scope, &addr, &hw, &enabled, &key); err != nil {
			existing.Close()
			return nil, err
		}
		if enabled && scope == l.ScopeID && addr == l.IPAddress && strings.EqualFold(mac.String(), hw) && key == clientKey && p.ReservationID == "" {
			p.ReservationID = rid
		} else {
			p.State = "conflict"
		}
	}
	if err := existing.Close(); err != nil {
		return nil, err
	}
	if err := existing.Err(); err != nil {
		return nil, err
	}
	err = control.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM dhcp_reservation_identity WHERE scope_id=? AND reservation_id<>? AND
 (ip_address=? OR (identity_type='client_id' AND client_key=?) OR (identity_type='mac' AND lower(client_key)=?)))`,
		l.ScopeID, p.ReservationID, l.IPAddress, clientKey, strings.ReplaceAll(mac.String(), ":", "")).Scan(&other)
	if err != nil {
		return nil, err
	}
	if other || p.State == "conflict" {
		if reviewed != "" {
			return nil, ErrDuplicate
		}
		p.State = "conflict"
		p.ReservationID = ""
		return p, nil
	}
	if p.ReservationID != "" {
		p.State = "submitted"
		var found bool
		err = current.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM dhcp_reservations r
    LEFT JOIN dhcp_reservation_identity i ON i.reservation_id=r.id AND i.enabled=1
    WHERE r.id=? AND r.enabled=1 AND r.scope_id=? AND r.ip_address=? AND lower(r.mac_address)=? AND COALESCE(i.client_key,'')=?)`,
			p.ReservationID, l.ScopeID, l.IPAddress, mac.String(), clientKey).Scan(&found)
		if err != nil {
			return nil, err
		}
		if found {
			p.State = "applied"
		}
		return p, nil
	}
	if reviewed == "" {
		return p, nil
	}
	// The lock makes mutation impossible, but a short lease can expire during review.
	var valid bool
	if err := current.QueryRowContext(ctx, "SELECT "+leasepolicy.LiveSQL+" FROM dhcp_leases WHERE id=?", id).Scan(&valid); err != nil {
		return nil, err
	}
	if !valid {
		return nil, ErrBindingChanged
	}
	p.ReservationID = uuid.NewString()
	if _, err := control.ExecContext(ctx, `INSERT INTO dhcp_reservations(id,scope_id,ip_address,mac_address,hostname,enabled)
 VALUES (?,?,?,?,?,1)`, p.ReservationID, l.ScopeID, l.IPAddress, mac.String(), l.Hostname); err != nil {
		return nil, fmt.Errorf("create reservation: %w", err)
	}
	if clientKey != "" {
		if _, err := control.ExecContext(ctx, `INSERT INTO dhcp_reservation_identity(reservation_id,scope_id,identity_type,client_key,ip_address,enabled)
    VALUES(?,?,'client_id',?,?,1)`, p.ReservationID, l.ScopeID, clientKey, l.IPAddress); err != nil {
			return nil, fmt.Errorf("link reservation: %w", err)
		}
	}
	if _, err := control.ExecContext(ctx, "COMMIT"); err != nil {
		return nil, err
	}
	p.State = "submitted"
	if current == control {
		p.State = "applied"
	}
	return p, nil
}
