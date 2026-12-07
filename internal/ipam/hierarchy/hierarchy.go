// Package hierarchy enforces the IPAM container model from SPEC §3.3.
//
// A container is an address-space boundary. It may strictly contain other
// containers or leaves, but it never allocates addresses itself. Sibling
// prefixes may not overlap, and a parent may not be its own ancestor. A
// container with live descendants or active holds must be retained or retired
// through an explicit decision, never shrunk or deleted out from under them.
package hierarchy

import (
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
)

// Errors are refusals, not warnings.
var (
	ErrNotFound       = errors.New("ipam prefix not found")
	ErrNotContainer   = errors.New("parent is not a container")
	ErrNotContained   = errors.New("child is not strictly contained in its parent")
	ErrSiblingOverlap = errors.New("prefix overlaps a sibling")
	ErrCycle          = errors.New("parent would form a cycle")
	ErrLeafOverlap    = errors.New("leaf overlaps another leaf")
	ErrCannotAllocate = errors.New("a container does not allocate addresses")
	ErrHasDescendants = errors.New("container still has active descendants")
	ErrHasHold        = errors.New("prefix still has an active hold")
)

// Kind is the node's role in the tree.
type Kind string

const (
	Container Kind = "CONTAINER"
	Leaf      Kind = "SUBNET"
)

// Node is a prefix row as the hierarchy service sees it.
type Node struct {
	ID        string
	SpaceID   string
	CIDR      string
	ParentID  string
	Kind      Kind
	Lifecycle string
}

// Manager works on the control database's ipam_subnets table.
type Manager struct{ db *sql.DB }

func New(db *sql.DB) *Manager { return &Manager{db: db} }

// ValidateCreate checks the complete hierarchy contract for a new node.
func (m *Manager) ValidateCreate(spaceID, parentID, cidr string, kind Kind) error {
	prefix, err := netip.ParsePrefix(strings.TrimSpace(cidr))
	if err != nil {
		return fmt.Errorf("invalid CIDR %q: %w", cidr, err)
	}
	if prefix.Addr().Is4In6() || (prefix.Addr().Is4() && prefix.Bits() > 32) {
		return fmt.Errorf("invalid CIDR family %q", cidr)
	}
	if kind != Container && kind != Leaf {
		return fmt.Errorf("invalid kind %q", kind)
	}
	if parentID == "" {
		return m.checkRoot(spaceID, prefix, kind)
	}

	parent, err := m.get(parentID)
	if err != nil {
		return err
	}
	if parent.Kind != Container {
		return fmt.Errorf("%w: %s", ErrNotContainer, parentID)
	}
	if parent.SpaceID != spaceID {
		return fmt.Errorf("%w: parent is in another network space", ErrNotContained)
	}
	parentPrefix, err := netip.ParsePrefix(parent.CIDR)
	if err != nil {
		return err
	}
	if !containsStrict(parentPrefix, prefix) {
		return fmt.Errorf("%w: %s not inside %s", ErrNotContained, cidr, parent.CIDR)
	}

	rows, err := m.db.Query(`
		SELECT id, cidr, kind FROM ipam_subnets
		WHERE space_id = ? AND parent_id = ? AND lifecycle_state = 'active'`,
		spaceID, parentID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, otherCIDR, otherKind string
		if err := rows.Scan(&id, &otherCIDR, &otherKind); err != nil {
			return err
		}
		other, err := netip.ParsePrefix(otherCIDR)
		if err != nil {
			return err
		}
		if overlaps(prefix, other) {
			if kind == Leaf && Kind(otherKind) == Leaf {
				return fmt.Errorf("%w: %s overlaps %s", ErrLeafOverlap, cidr, otherCIDR)
			}
			return fmt.Errorf("%w: %s overlaps sibling %s", ErrSiblingOverlap, cidr, id)
		}
	}
	return rows.Err()
}

// ValidateParentChange rejects a move that would form a cycle or escape the
// strict-containment rule. Topology is not changed by an ordinary PATCH.
func (m *Manager) ValidateParentChange(id, parentID string) error {
	if parentID == "" {
		return nil
	}
	if id == parentID {
		return fmt.Errorf("%w: %s", ErrCycle, id)
	}
	current, err := m.get(id)
	if err != nil {
		return err
	}
	prefix, err := netip.ParsePrefix(current.CIDR)
	if err != nil {
		return err
	}
	// Walk upward: if the new parent is below the node, a cycle would result.
	for p := parentID; p != ""; {
		parent, err := m.get(p)
		if err != nil {
			return err
		}
		if parent.ID == id {
			return fmt.Errorf("%w: %s is a descendant of %s", ErrCycle, parentID, id)
		}
		pp, err := netip.ParsePrefix(parent.CIDR)
		if err != nil {
			return err
		}
		// Moving the node under a descendant is the cycle case: the new parent
		// must strictly contain the node, and a descendant never does.
		if containsStrict(prefix, pp) {
			return fmt.Errorf("%w: %s is a descendant of %s", ErrCycle, parentID, id)
		}
		if !containsStrict(pp, prefix) {
			return fmt.Errorf("%w: %s does not contain %s", ErrNotContained, parent.CIDR, current.CIDR)
		}
		p = parent.ParentID
	}
	return nil
}

// ValidateAllocation refuses a container as a direct allocation source.
func (m *Manager) ValidateAllocation(prefixID string) error {
	n, err := m.get(prefixID)
	if err != nil {
		return err
	}
	if n.Kind == Container {
		return fmt.Errorf("%w: %s", ErrCannotAllocate, prefixID)
	}
	return nil
}

// ValidateRemoval refuses to delete, shrink or retire a prefix that still has
// active descendants or an active hold. The caller passes the dataplane handle
// holding resource_hold so the guard spans both planes.
func (m *Manager) ValidateRemoval(prefixID string, holds *sql.DB) error {
	n, err := m.get(prefixID)
	if err != nil {
		return err
	}
	var children int
	if err := m.db.QueryRow(`
		SELECT COUNT(*) FROM ipam_subnets
		WHERE parent_id = ? AND lifecycle_state = 'active'`, prefixID).Scan(&children); err != nil {
		return err
	}
	if children > 0 {
		return fmt.Errorf("%w: %s has %d active children", ErrHasDescendants, prefixID, children)
	}
	if holds == nil {
		return nil
	}
	prefix, err := netip.ParsePrefix(n.CIDR)
	if err != nil {
		return err
	}
	lo, hi := prefixBounds(prefix)
	rows, err := holds.Query(`SELECT lo, hi FROM resource_hold WHERE family = ?`,
		family(prefix.Addr()))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var blo, bhi []byte
		if err := rows.Scan(&blo, &bhi); err != nil {
			return err
		}
		a, ok1 := netip.AddrFromSlice(blo)
		b, ok2 := netip.AddrFromSlice(bhi)
		// Any intersection with the prefix blocks removal. A hold that merely
		// touches the boundary still keeps an address unavailable.
		if ok1 && ok2 && compare(a, hi) <= 0 && compare(b, lo) >= 0 {
			return fmt.Errorf("%w: %s overlaps an active hold", ErrHasHold, prefixID)
		}
	}
	return rows.Err()
}

func (m *Manager) get(id string) (*Node, error) {
	n := &Node{}
	err := m.db.QueryRow(`
		SELECT id, space_id, cidr, COALESCE(parent_id,''), kind, lifecycle_state
		FROM ipam_subnets WHERE id = ?`, id).
		Scan(&n.ID, &n.SpaceID, &n.CIDR, &n.ParentID, &n.Kind, &n.Lifecycle)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	if err != nil {
		return nil, err
	}
	return n, nil
}

func (m *Manager) checkRoot(spaceID string, prefix netip.Prefix, kind Kind) error {
	rows, err := m.db.Query(`
		SELECT id, cidr, kind FROM ipam_subnets
		WHERE space_id = ? AND parent_id IS NULL AND lifecycle_state = 'active'`, spaceID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, cidr, otherKind string
		if err := rows.Scan(&id, &cidr, &otherKind); err != nil {
			return err
		}
		other, err := netip.ParsePrefix(cidr)
		if err != nil {
			return err
		}
		if kind == Leaf && Kind(otherKind) == Leaf && overlaps(prefix, other) {
			return fmt.Errorf("%w: %s overlaps leaf %s", ErrLeafOverlap, prefix, id)
		}
		if kind == Container && overlaps(prefix, other) && !containsStrict(other, prefix) && !containsStrict(prefix, other) {
			return fmt.Errorf("%w: %s crosses root %s", ErrSiblingOverlap, prefix, id)
		}
	}
	return rows.Err()
}

func containsStrict(parent, child netip.Prefix) bool {
	// Compare in the same family. A v4 prefix and a v6 prefix never contain
	// each other, and mixing their bit widths would make /8 "contain" a /16
	// only by accident of the 128-bit view.
	if parent.Addr().Is4() != child.Addr().Is4() {
		return false
	}
	if parent.Bits() >= child.Bits() {
		return false
	}
	return parent.Contains(child.Addr()) && parent.Contains(lastAddr(child))
}

func overlaps(a, b netip.Prefix) bool {
	return a.Contains(b.Addr()) || b.Contains(a.Addr()) ||
		a.Contains(lastAddr(b)) || b.Contains(lastAddr(a))
}

// lastAddr returns the highest address inside the prefix. It works in the
// prefix's own family so a v4 /8 and a v6 /8 are not confused.
func lastAddr(p netip.Prefix) netip.Addr {
	addr := p.Addr()
	bits := 32
	if addr.Is6() {
		bits = 128
	}
	b := addr.AsSlice()
	hostBits := bits - p.Bits()
	for i := 0; i < hostBits; i++ {
		idx := len(b) - 1 - i/8
		if idx < 0 {
			break
		}
		b[idx] |= 1 << uint(i%8)
	}
	out, ok := netip.AddrFromSlice(b)
	if !ok {
		return addr
	}
	return out
}

func prefixBounds(p netip.Prefix) (netip.Addr, netip.Addr) {
	return p.Addr(), lastAddr(p)
}

func family(addr netip.Addr) int {
	if addr.Is4() {
		return 4
	}
	return 6
}

func compare(a, b netip.Addr) int {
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

// Used by tests that need the parsed form without importing netip.
func ParseCIDR(s string) (*net.IPNet, error) {
	_, n, err := net.ParseCIDR(s)
	return n, err
}
