package reservation

import (
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"strings"

	"github.com/google/uuid"
)

// IdentityType is the kind of client identity an operator declared.
type IdentityType string

const (
	IdentityMAC      IdentityType = "mac"
	IdentityClientID IdentityType = "client_id"
	IdentityDUIDIANA IdentityType = "duid_iaid_na"
	IdentityDUIDIAPD IdentityType = "duid_iaid_pd"
)

// ErrIdentityConflict means one identity was claimed by two different
// reservations in the same scope. It is a refusal, not a silent overwrite.
var ErrIdentityConflict = errors.New("identity conflict")

// Identity is a normalized client identity. The key is always canonical hex
// bytes, so the same bytes always resolve to the same reservation regardless
// of how an operator wrote them.
type Identity struct {
	Type IdentityType
	Key  string
}

// NewIdentity normalizes and validates a client identity. A MAC is six bytes;
// a DUID+IAID identity carries the DUID followed by a four-byte IAID. An
// invalid identity is refused before it can ever select a reservation.
func NewIdentity(kind IdentityType, key string) (Identity, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return Identity{}, fmt.Errorf("%w: empty client key", ErrInvalidData)
	}
	switch kind {
	case IdentityMAC:
		raw, err := net.ParseMAC(key)
		if err != nil || len(raw) != 6 {
			return Identity{}, fmt.Errorf("%w: invalid MAC %q", ErrInvalidData, key)
		}
		return Identity{Type: kind, Key: strings.ToUpper(hex.EncodeToString(raw))}, nil
	case IdentityClientID, IdentityDUIDIANA, IdentityDUIDIAPD:
		raw, err := hex.DecodeString(strings.TrimPrefix(key, "0x"))
		if err != nil || len(raw) == 0 {
			return Identity{}, fmt.Errorf("%w: invalid %s key %q", ErrInvalidData, kind, key)
		}
		if (kind == IdentityDUIDIANA || kind == IdentityDUIDIAPD) && len(raw) < 5 {
			return Identity{}, fmt.Errorf("%w: %s needs a DUID plus a 4-byte IAID", ErrInvalidData, kind)
		}
		return Identity{Type: kind, Key: strings.ToLower(hex.EncodeToString(raw))}, nil
	default:
		return Identity{}, fmt.Errorf("%w: unknown identity type %q", ErrInvalidData, kind)
	}
}

// CreateScopedReservation creates a reservation identified by a scoped client
// identity. The same MAC may exist in two scopes because uniqueness is scoped,
// never global. A repeat of the same identity with the same address is
// idempotent; a repeat with a different address is a conflict and is audited.
func (m *Manager) CreateScopedReservation(scopeID, ip string, ident Identity, hostname, actor string) (*Reservation, error) {
	if scopeID == "" || ip == "" {
		return nil, fmt.Errorf("%w: scope_id and ip_address are required", ErrInvalidData)
	}
	if _, err := NewIdentity(ident.Type, ident.Key); err != nil {
		m.auditConflict(scopeID, ident, ip, "invalid_identity")
		return nil, err
	}
	if err := m.checkScopeIP(scopeID, ip); err != nil {
		return nil, err
	}

	tx, err := m.db.Begin()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var existingID, existingIP string
	err = tx.QueryRow(`
		SELECT reservation_id, ip_address FROM dhcp_reservation_identity
		WHERE scope_id = ? AND identity_type = ? AND client_key = ?`,
		scopeID, string(ident.Type), ident.Key).Scan(&existingID, &existingIP)
	switch {
	case err == nil && existingIP == ip:
		// Same identity, same address, same scope: a retry of a committed
		// operation. Return that reservation instead of creating a second one.
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return &Reservation{
			ID: existingID, ScopeID: scopeID, IPAddress: existingIP,
			Hostname: hostname, Enabled: true,
		}, nil
	case err == nil:
		_ = tx.Rollback()
		m.auditConflict(scopeID, ident, ip, "identity_has_another_address")
		return nil, fmt.Errorf("%w: identity already resolves to %s", ErrIdentityConflict, existingIP)
	case !errors.Is(err, sql.ErrNoRows):
		return nil, err
	}

	var otherID string
	err = tx.QueryRow(`
		SELECT reservation_id FROM dhcp_reservation_identity
		WHERE scope_id = ? AND ip_address = ? LIMIT 1`, scopeID, ip).Scan(&otherID)
	if err == nil {
		_ = tx.Rollback()
		m.auditConflict(scopeID, ident, ip, "address_has_another_identity")
		return nil, fmt.Errorf("%w: address %s already belongs to another identity", ErrIdentityConflict, ip)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}

	id := uuid.New().String()
	if _, err := tx.Exec(`
		INSERT INTO dhcp_reservation_identity
			(reservation_id, scope_id, identity_type, client_key, ip_address, enabled)
		VALUES (?, ?, ?, ?, ?, 1)`,
		id, scopeID, string(ident.Type), ident.Key, ip); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			_ = tx.Rollback()
			m.auditConflict(scopeID, ident, ip, "concurrent_identity_claim")
			return nil, fmt.Errorf("%w: concurrent claim for this identity", ErrIdentityConflict)
		}
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &Reservation{
		ID: id, ScopeID: scopeID, IPAddress: ip,
		Hostname: hostname, Enabled: true,
	}, nil
}

// GetScopedReservation resolves an identity within one scope. An identity that
// matches in another scope is deliberately invisible: that is the cross-VRF
// boundary R11-020 requires.
func (m *Manager) GetScopedReservation(scopeID string, ident Identity) (*Reservation, error) {
	if scopeID == "" {
		return nil, fmt.Errorf("%w: scope_id is required", ErrInvalidData)
	}
	if _, err := NewIdentity(ident.Type, ident.Key); err != nil {
		m.auditConflict(scopeID, ident, "", "invalid_identity")
		return nil, err
	}
	r := &Reservation{}
	var hostname sql.NullString
	err := m.db.QueryRow(`
		SELECT i.reservation_id,i.scope_id,i.ip_address,COALESCE(r.mac_address,''),r.hostname,i.enabled
    FROM dhcp_reservation_identity i LEFT JOIN dhcp_reservations r ON r.id=i.reservation_id
    WHERE i.scope_id=? AND i.identity_type=? AND i.client_key=? AND i.enabled=1`,
		scopeID, string(ident.Type), ident.Key).
		Scan(&r.ID, &r.ScopeID, &r.IPAddress, &r.MACAddress, &hostname, &r.Enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r.Hostname = hostname.String
	return r, nil
}

// GetLegacyReservationByScopeMAC is the compatibility path for reservations
// created before the scoped identity table existed. It only accepts a row that
// belongs to this scope, so the old global UNIQUE column can never be used to
// hand an address to a client in another scope.
func (m *Manager) GetLegacyReservationByScopeMAC(scopeID, mac string) (*Reservation, error) {
	if scopeID == "" {
		return nil, nil
	}
	r, err := m.GetReservationByMAC(mac)
	if err != nil || r == nil || r.ScopeID != scopeID {
		return nil, err
	}
	var scoped bool
	if err := m.db.QueryRow("SELECT EXISTS(SELECT 1 FROM dhcp_reservation_identity WHERE reservation_id=?)", r.ID).Scan(&scoped); err != nil {
		return nil, err
	}
	if scoped {
		return nil, nil
	}
	return r, nil
}

// checkScopeIP refuses a reservation outside the scope's declared subnet.
func (m *Manager) checkScopeIP(scopeID, ip string) error {
	var subnet, startIP, endIP string
	if err := m.db.QueryRow(`SELECT subnet, start_ip, end_ip FROM dhcp_scopes WHERE id = ?`, scopeID).
		Scan(&subnet, &startIP, &endIP); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: scope %s does not exist", ErrInvalidData, scopeID)
		}
		return err
	}
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return fmt.Errorf("%w: invalid IP %q", ErrInvalidData, ip)
	}
	if _, cidr, err := net.ParseCIDR(subnet); err == nil && !cidr.Contains(parsed) {
		return fmt.Errorf("%w: IP %s is outside scope subnet %s", ErrOutOfRange, ip, subnet)
	}
	if startIP != "" && endIP != "" {
		lo, hi := net.ParseIP(startIP), net.ParseIP(endIP)
		if lo != nil && hi != nil && !ipInRangeInclusive(parsed, lo, hi) {
			return fmt.Errorf("%w: IP %s outside scope range %s..%s", ErrOutOfRange, ip, startIP, endIP)
		}
	}
	return nil
}

// auditConflict records a refused identity claim. It never rewrites history:
// the audit row is a fact about a refusal, not mutable state.
func (m *Manager) auditConflict(scopeID string, ident Identity, ip, reason string) {
	if ident.Key == "" {
		ident.Key = "<empty>"
	}
	_, _ = m.db.Exec(`
		INSERT INTO dhcp_identity_conflict_audit
			(id, scope_id, identity_type, client_key, attempted_ip, existing_reservation_id, reason)
		VALUES (?, ?, ?, ?, ?, '', ?)`,
		uuid.New().String(), scopeID, string(ident.Type), ident.Key, ip, reason)
}
