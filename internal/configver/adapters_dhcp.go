package configver

import (
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/jincaiw/GoDDI/internal/dhcp/scope"
	"github.com/jincaiw/GoDDI/internal/ipam/subnet"
)

// DHCPScopeContent is a complete snapshot of a DHCP scope's publishable state.
//
// It is a snapshot, not a patch: every field is present, including zero values.
// Storing a patch would make a revision impossible to read as "this is what the
// scope was", and a diff between two patches would report fields that merely
// happened to be omitted.
//
// Timestamps are excluded. They change on every write, so including them would
// make every publish look like it changed something and would drown the fields
// an operator actually needs to compare.
type DHCPScopeContent struct {
	Name             string `json:"name"`
	Interface        string `json:"interface"`
	Subnet           string `json:"subnet"`
	StartIP          string `json:"start_ip"`
	EndIP            string `json:"end_ip"`
	SubnetMask       string `json:"subnet_mask"`
	Router           string `json:"router"`
	DNSServers       string `json:"dns_servers"`
	NTPServers       string `json:"ntp_servers"`
	DomainName       string `json:"domain_name"`
	LeaseTime        int    `json:"lease_time"`
	MaxLeaseTime     int    `json:"max_lease_time"`
	Enabled          bool   `json:"enabled"`
	PingCheckEnabled bool   `json:"ping_check_enabled"`
	DNSUpdates       bool   `json:"dns_updates"`
	Comment          string `json:"comment"`

	// The v2 contract expresses a scope with camelCase fields and names the
	// subnet by its IPAM id rather than by CIDR. An adapter is the boundary
	// that translates a public representation into the control plane's own, so
	// both shapes are accepted here; see ADR-0016. When a field is given in
	// both forms the explicit snake_case one wins, because that is the shape
	// configver already stored before the v2 surface existed.
	SubnetID     string `json:"subnetId"`
	LeaseSeconds int    `json:"leaseSeconds"`
}

// normalise resolves the two accepted representations into one. It does not
// guess a subnet: a subnetId that names no row is an error, because writing a
// scope with no subnet would hand clients no usable range.
func (c *DHCPScopeContent) normalise(lookupSubnetCIDR func(id string) (string, error)) error {
	if c.Subnet == "" && c.SubnetID != "" {
		if lookupSubnetCIDR == nil {
			return fmt.Errorf("subnetId %s cannot be resolved without a subnet lookup", c.SubnetID)
		}
		cidr, err := lookupSubnetCIDR(c.SubnetID)
		if err != nil {
			return fmt.Errorf("subnetId %s: %w", c.SubnetID, err)
		}
		c.Subnet = cidr
	}
	if c.LeaseTime == 0 && c.LeaseSeconds != 0 {
		c.LeaseTime = c.LeaseSeconds
	}
	return nil
}

// DHCPScopeAdapter publishes DHCP scopes.
type DHCPScopeAdapter struct{}

// NewDHCPScopeAdapter returns an adapter for DHCP scope configuration.
func NewDHCPScopeAdapter() *DHCPScopeAdapter { return &DHCPScopeAdapter{} }

func (*DHCPScopeAdapter) Type() ResourceType { return ResourceDHCPScope }

// Validate reuses the scope package's own rules rather than restating them.
//
// A publish that accepts a configuration the storage layer would reject is
// worse than a publish that rejects it: the revision is recorded as applied
// while the resource never actually changed.
func (*DHCPScopeAdapter) Validate(content json.RawMessage) error {
	var c DHCPScopeContent
	if err := json.Unmarshal(content, &c); err != nil {
		return fmt.Errorf("decode scope content: %w", err)
	}

	// A snapshot must be complete. ValidateScopeOptions deliberately passes an
	// all-empty options value (it cannot tell "update nothing" from "empty"),
	// so the required fields are checked here.
	if c.Name == "" {
		return fmt.Errorf("name is required")
	}
	// A v2 draft names its subnet by id; the CIDR is resolved in Apply, which
	// has the transaction needed to look it up. Validate only checks that some
	// subnet reference exists, so a draft that names neither is still refused.
	if c.Subnet == "" && c.SubnetID == "" {
		return fmt.Errorf("subnet is required")
	}
	// A v2 draft names the subnet by id and carries no explicit range, so a
	// scope derived that way is validated on what it does carry. Requiring
	// start_ip here would reject every scope the v2 API can produce.
	if c.StartIP == "" || c.EndIP == "" {
		if c.SubnetID == "" {
			return fmt.Errorf("start_ip and end_ip are required")
		}
	}

	// The deep check needs a resolved range. When the draft names the subnet by
	// id and carries no range, the range is derived in Apply, which resolves the
	// CIDR inside the transaction; validating here would reject on values this
	// stage cannot compute yet.
	if c.StartIP == "" || c.EndIP == "" {
		return nil
	}

	if err := scope.ValidateScopeOptions(scope.ScopeOptions{
		Name:         c.Name,
		Subnet:       c.Subnet,
		StartIP:      c.StartIP,
		EndIP:        c.EndIP,
		LeaseTime:    &c.LeaseTime,
		MaxLeaseTime: &c.MaxLeaseTime,
	}); err != nil {
		return err
	}
	return nil
}

func (*DHCPScopeAdapter) Exists(q Queryer, id string) (bool, error) {
	var one int
	err := q.QueryRow(`SELECT 1 FROM dhcp_scopes WHERE id = ?`, id).Scan(&one)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (*DHCPScopeAdapter) Apply(tx *sql.Tx, id string, content json.RawMessage) error {
	var c DHCPScopeContent
	if err := json.Unmarshal(content, &c); err != nil {
		return fmt.Errorf("decode scope content: %w", err)
	}
	if err := c.normalise(func(subnetID string) (string, error) {
		var cidr string
		err := tx.QueryRow(`SELECT cidr FROM ipam_subnets WHERE id = ?`, subnetID).Scan(&cidr)
		if err != nil {
			return "", fmt.Errorf("no IPAM subnet with that id: %w", err)
		}
		return cidr, nil
	}); err != nil {
		return err
	}
	// A scope with no explicit range gets the subnet's usable host range. That
	// is what the subnet-derived path produces, and it is derived rather than
	// invented: the same function the IPAM generator uses computes it.
	derived := false
	if c.StartIP == "" || c.EndIP == "" {
		start, end, err := subnet.UsableHostRange(c.Subnet)
		if err != nil {
			return fmt.Errorf("scope %s has no address range and %q has no usable hosts: %w",
				id, c.Subnet, err)
		}
		c.StartIP, c.EndIP = start, end
		derived = true
	}

	// Validate again now that the range exists. Validate returns early when the
	// draft carries no range -- it cannot compute one without the transaction --
	// so a v2 draft naming the subnet by id would otherwise reach the database
	// with unchecked lease timers and an unchecked derived range. This is the
	// same check, run at the point where its inputs are finally known.
	if derived {
		if err := scope.ValidateScopeOptions(scope.ScopeOptions{
			Name:         c.Name,
			Subnet:       c.Subnet,
			StartIP:      c.StartIP,
			EndIP:        c.EndIP,
			LeaseTime:    &c.LeaseTime,
			MaxLeaseTime: &c.MaxLeaseTime,
		}); err != nil {
			return fmt.Errorf("scope %s: %w", id, err)
		}
	}

	// An empty string is stored as NULL for the optional columns, matching what
	// the scope manager writes. Storing "" instead would make the column
	// inconsistently NULL-or-empty depending on which path last wrote it, and
	// the read path (sql.NullString) would then report "" either way -- a
	// difference invisible until something starts filtering on IS NULL.
	res, err := tx.Exec(`UPDATE dhcp_scopes SET
			name = ?, interface = ?, subnet = ?, start_ip = ?, end_ip = ?,
			subnet_mask = ?, router = ?, dns_servers = ?, ntp_servers = ?,
			domain_name = ?, lease_time = ?, max_lease_time = ?,
			enabled = ?, ping_check_enabled = ?, dns_updates = ?, comment = ?,
			updated_at = datetime('now')
		WHERE id = ?`,
		c.Name, nullIfEmpty(c.Interface), c.Subnet, c.StartIP, c.EndIP,
		nullIfEmpty(c.SubnetMask), nullIfEmpty(c.Router), nullIfEmpty(c.DNSServers),
		nullIfEmpty(c.NTPServers), nullIfEmpty(c.DomainName),
		c.LeaseTime, nullIfZero(c.MaxLeaseTime),
		c.Enabled, c.PingCheckEnabled, c.DNSUpdates, nullIfEmpty(c.Comment), id)
	if err != nil {
		return fmt.Errorf("update scope: %w", err)
	}

	// The row must exist: Exists() ran before the revision was written, and a
	// zero-row update here would mean the scope was deleted in between, in
	// which case the revision must not be reported as applied.
	affected, err := res.RowsAffected()
	if err == nil && affected == 0 {
		return fmt.Errorf("scope %s disappeared before the release was applied", id)
	}
	return nil
}

// Notify is a no-op: the DHCP server reads scopes from the database on every
// request (scope.Manager.FindScopeByIP), so a committed write is already
// visible to the data plane. There is no cache to invalidate.
//
// If a scope cache is ever added, this must call into it. The release queue
// exists precisely so that such a change is a one-line edit here instead of a
// silently stale data plane.
func (*DHCPScopeAdapter) Notify(string) error { return nil }

func nullIfZero(n int) any {
	if n == 0 {
		return nil
	}
	return n
}
