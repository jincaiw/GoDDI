package zone

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/miekg/dns"
)

// ZoneType represents the type of a DNS zone.
type ZoneType string

const (
	ZoneTypePrimary   ZoneType = "primary"
	ZoneTypeSecondary ZoneType = "secondary"
	ZoneTypeStub      ZoneType = "stub"
	ZoneTypeForward   ZoneType = "forward"
	ZoneTypeReverse   ZoneType = "reverse"
	ZoneTypeAllowed   ZoneType = "allowed"
	ZoneTypeBlocked   ZoneType = "blocked"
	// ZoneTypeCatalog is a Catalog Zone (RFC 9432) listing its member zones
	// via PTR records under "members".
	ZoneTypeCatalog ZoneType = "catalog"
)

// ACL kinds used with ZoneACL.ACLAllows.
const (
	ACLQuery    = "query"
	ACLTransfer = "transfer"
	ACLUpdate   = "update"
)

// ValidZoneTypes contains all valid zone types.
var ValidZoneTypes = []ZoneType{ZoneTypePrimary, ZoneTypeSecondary, ZoneTypeStub, ZoneTypeForward, ZoneTypeReverse, ZoneTypeAllowed, ZoneTypeBlocked, ZoneTypeCatalog}

// Query access modes (Technitium parity). The empty value keeps the
// historic behavior: unrestricted unless AllowQuery lists entries.
const (
	QueryAccessDefault                  = ""                            // list-based behavior
	QueryAccessAllow                    = "allow"                       // allow everyone
	QueryAccessDeny                     = "deny"                        // deny everyone
	QueryAccessAllowOnlyPrivateNetworks = "allow_only_private_networks" // RFC1918/ULA/loopback/link-local only
)

// ZoneACL controls per-zone access. Empty lists mean unrestricted for the
// corresponding kind; a configured list accepts both single IPs and CIDRs.
type ZoneACL struct {
	// QueryAccess overrides list-based query control when set.
	QueryAccess   string   `json:"query_access,omitempty"`
	AllowQuery    []string `json:"allow_query,omitempty"`
	AllowTransfer []string `json:"allow_transfer,omitempty"`
	AllowUpdate   []string `json:"allow_update,omitempty"`
	// Notify lists the addresses that receive a NOTIFY (RFC 1996) whenever
	// the zone's serial is bumped (primary zones only).
	Notify []string `json:"notify,omitempty"`
}

// ACLAllows reports whether ip is permitted for the given ACL kind.
func (a *ZoneACL) ACLAllows(kind, ip string) bool {
	if a == nil {
		return true
	}
	if kind == ACLQuery {
		switch a.QueryAccess {
		case QueryAccessDeny:
			return false
		case QueryAccessAllow:
			return true
		case QueryAccessAllowOnlyPrivateNetworks:
			return isPrivateNetworkIP(ip)
		}
	}
	var list []string
	switch kind {
	case ACLQuery:
		list = a.AllowQuery
	case ACLTransfer:
		list = a.AllowTransfer
	case ACLUpdate:
		list = a.AllowUpdate
	default:
		return true
	}
	if len(list) == 0 {
		return true
	}
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return false
	}
	for _, entry := range list {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if strings.Contains(entry, "/") {
			if _, ipNet, err := net.ParseCIDR(entry); err == nil && ipNet.Contains(parsed) {
				return true
			}
			continue
		}
		if p := net.ParseIP(entry); p != nil && parsed.Equal(p) {
			return true
		}
	}
	return false
}

// isPrivateNetworkIP reports whether ip belongs to a private network
// (RFC 1918 / ULA), loopback or link-local scope.
func isPrivateNetworkIP(ip string) bool {
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return false
	}
	return parsed.IsPrivate() || parsed.IsLoopback() || parsed.IsLinkLocalUnicast() ||
		parsed.IsLinkLocalMulticast()
}

// GetNotify returns the NOTIFY target list (nil-safe).
func (a *ZoneACL) GetNotify() []string {
	if a == nil {
		return nil
	}
	return a.Notify
}

// parseZoneACL decodes the acl JSON column; empty/invalid yields nil.
func parseZoneACL(s string) *ZoneACL {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	var acl ZoneACL
	if err := json.Unmarshal([]byte(s), &acl); err != nil {
		return nil
	}
	return &acl
}

// marshalZoneACL encodes the ACL for storage; nil becomes SQL NULL.
func marshalZoneACL(a *ZoneACL) interface{} {
	if a == nil {
		return nil
	}
	b, err := json.Marshal(a)
	if err != nil {
		return nil
	}
	return string(b)
}

// Zone represents a DNS zone with full metadata.
type Zone struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	Type           string   `json:"type"`
	Enabled        bool     `json:"enabled"`
	DNSSECEnabled  bool     `json:"dnssec_enabled"`
	DefaultTTL     int      `json:"default_ttl"`
	SOA_MName      string   `json:"soa_mname"`
	SOA_RName      string   `json:"soa_rname"`
	Serial         uint32   `json:"serial"`
	Refresh        int      `json:"refresh"`
	Retry          int      `json:"retry"`
	Expire         int      `json:"expire"`
	Minimum        int      `json:"minimum"`
	TransferPolicy string   `json:"transfer_policy,omitempty"`
	UpdatePolicy   string   `json:"update_policy,omitempty"`
	ACL            *ZoneACL `json:"acl,omitempty"`
	// Catalog is the name of the catalog zone this zone belongs to
	// (RFC 9432 membership; empty when not a member).
	Catalog      string    `json:"catalog,omitempty"`
	RecordsCount int       `json:"records_count"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// ZoneOptions contains options for creating or updating a zone.
type ZoneOptions struct {
	Name           string   `json:"name"`
	Type           string   `json:"type"`
	Enabled        *bool    `json:"enabled,omitempty"`
	DNSSECEnabled  *bool    `json:"dnssec_enabled,omitempty"`
	DefaultTTL     *int     `json:"default_ttl,omitempty"`
	SOA_MName      string   `json:"soa_mname,omitempty"`
	SOA_RName      string   `json:"soa_rname,omitempty"`
	Refresh        *int     `json:"refresh,omitempty"`
	Retry          *int     `json:"retry,omitempty"`
	Expire         *int     `json:"expire,omitempty"`
	Minimum        *int     `json:"minimum,omitempty"`
	TransferPolicy string   `json:"transfer_policy,omitempty"`
	UpdatePolicy   string   `json:"update_policy,omitempty"`
	ACL            *ZoneACL `json:"acl,omitempty"`
	// Catalog sets the catalog zone membership (name of a catalog zone).
	Catalog string `json:"catalog,omitempty"`
}

// ZoneFilter contains filter options for listing zones.
type ZoneFilter struct {
	Viewer   *Subject `json:"-"`
	Page     int      `json:"page"`
	PageSize int      `json:"page_size"`
	Type     string   `json:"type,omitempty"`
	Enabled  *bool    `json:"enabled,omitempty"`
	Name     string   `json:"name,omitempty"`
}

// ZoneManager provides CRUD operations for DNS zones.
type ZoneManager struct {
	db        *sql.DB
	zoneStore *Store
}

// NewZoneManager creates a new ZoneManager.
func NewZoneManager(db *sql.DB, zoneStore *Store) *ZoneManager {
	return &ZoneManager{
		db:        db,
		zoneStore: zoneStore,
	}
}

// CreateZone creates a new DNS zone.
func (m *ZoneManager) CreateZone(opts ZoneOptions) (*Zone, error) {
	if opts.Name == "" {
		return nil, fmt.Errorf("zone name is required")
	}
	if opts.Type == "" {
		opts.Type = string(ZoneTypePrimary)
	}
	if !isValidZoneType(opts.Type) {
		return nil, fmt.Errorf("invalid zone type: %s", opts.Type)
	}
	// R11-012: a zone type whose whole function is to reach another server
	// cannot be created without telling it where that server is. Accepting one
	// would leave a secondary that can never sync and a forward zone that
	// silently answers nothing, and the operator would only find out when a
	// name failed to resolve.
	//
	// The primary address lives in transfer_policy, which is also where the
	// TSIG credentials go, so an empty policy is the exact "not configured"
	// condition.
	switch ZoneType(opts.Type) {
	case ZoneTypeSecondary, ZoneTypeStub:
		if strings.TrimSpace(opts.TransferPolicy) == "" {
			return nil, fmt.Errorf("a %s zone requires transfer_policy naming its primary server", opts.Type)
		}
	}
	if opts.ACL != nil && !validQueryAccess(opts.ACL.QueryAccess) {
		return nil, fmt.Errorf("invalid query_access: %s", opts.ACL.QueryAccess)
	}
	if opts.Catalog != "" {
		catalogName := strings.TrimSuffix(strings.ToLower(opts.Catalog), ".") + "."
		if err := m.validateCatalogMembership(opts.Type, catalogName); err != nil {
			return nil, err
		}
		opts.Catalog = catalogName
	}

	// Normalize zone name: ensure trailing dot for FQDN.
	name := strings.TrimSuffix(strings.ToLower(opts.Name), ".")
	name += "."

	// Check for duplicate.
	var count int
	err := m.db.QueryRow("SELECT COUNT(*) FROM dns_zones WHERE name = ?", name).Scan(&count)
	if err != nil {
		return nil, fmt.Errorf("checking duplicate zone: %w", err)
	}
	if count > 0 {
		return nil, fmt.Errorf("zone already exists: %s", name)
	}

	// Set defaults.
	defaultTTL := 3600
	if opts.DefaultTTL != nil {
		defaultTTL = *opts.DefaultTTL
	}
	refresh := 3600
	if opts.Refresh != nil {
		refresh = *opts.Refresh
	}
	retry := 600
	if opts.Retry != nil {
		retry = *opts.Retry
	}
	expire := 86400
	if opts.Expire != nil {
		expire = *opts.Expire
	}
	minimum := 300
	if opts.Minimum != nil {
		minimum = *opts.Minimum
	}
	if err := validateRecordTTL(defaultTTL); err != nil {
		return nil, fmt.Errorf("invalid default TTL: %w", err)
	}
	if err := validateSOATimer("refresh", refresh); err != nil {
		return nil, err
	}
	if err := validateSOATimer("retry", retry); err != nil {
		return nil, err
	}
	if err := validateSOATimer("expire", expire); err != nil {
		return nil, err
	}
	if err := validateRecordTTL(minimum); err != nil {
		return nil, fmt.Errorf("invalid SOA minimum: %w", err)
	}
	enabled := true
	if opts.Enabled != nil {
		enabled = *opts.Enabled
	}

	// SOA defaults.
	soaMName := opts.SOA_MName
	if soaMName == "" {
		soaMName = "ns1." + name
	}
	if !strings.HasSuffix(soaMName, ".") {
		soaMName += "."
	}
	soaRName := opts.SOA_RName
	if soaRName == "" {
		soaRName = "admin." + name
	}
	if !strings.HasSuffix(soaRName, ".") {
		soaRName += "."
	}

	// Generate serial: YYYYMMDDNN format. We use the global max serial as
	// the lower bound to ensure a freshly-created zone does not collide
	// with serial numbers already issued today.
	serial := generateSerial(m.db)

	id := uuid.New().String()
	tx, err := m.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("begin zone creation transaction: %w", err)
	}
	defer tx.Rollback()
	_, err = tx.Exec(`
		INSERT INTO dns_zones (id, name, type, enabled, dnssec_enabled, default_ttl,
			soa_mname, soa_rname, serial, refresh, retry, expire, minimum,
			transfer_policy, update_policy, acl, catalog)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, id, name, opts.Type, enabled, false, defaultTTL,
		soaMName, soaRName, serial, refresh, retry, expire, minimum,
		opts.TransferPolicy, opts.UpdatePolicy, marshalZoneACL(opts.ACL), opts.Catalog)
	if err != nil {
		return nil, fmt.Errorf("inserting zone: %w", err)
	}

	// RFC 9432 membership: materialise a PTR record inside the catalog zone.
	var catalogID string
	if opts.Catalog != "" {
		catalogID, err = addCatalogMembershipTx(tx, opts.Catalog, name)
		if err != nil {
			return nil, fmt.Errorf("adding catalog membership: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit zone creation transaction: %w", err)
	}
	if catalogID != "" {
		if rm := m.recordManagerForClone(); rm != nil {
			rm.notifyPrimary(catalogID)
		}
	}

	zone := &Zone{
		ID:             id,
		Name:           name,
		Type:           opts.Type,
		Enabled:        enabled,
		DNSSECEnabled:  false,
		DefaultTTL:     defaultTTL,
		SOA_MName:      soaMName,
		SOA_RName:      soaRName,
		Serial:         serial,
		Refresh:        refresh,
		Retry:          retry,
		Expire:         expire,
		Minimum:        minimum,
		TransferPolicy: opts.TransferPolicy,
		UpdatePolicy:   opts.UpdatePolicy,
		ACL:            opts.ACL,
		Catalog:        strings.TrimSuffix(opts.Catalog, "."),
	}

	// Reload in-memory zone store.
	if m.zoneStore != nil {
		m.zoneStore.Reload()
	}

	return zone, nil
}

// GetZone retrieves a zone by ID.
func (m *ZoneManager) GetZone(id string) (*Zone, error) {
	if id == "" {
		return nil, fmt.Errorf("zone id is required")
	}

	var z Zone
	var transferPolicy, updatePolicy, aclJSON sql.NullString
	err := m.db.QueryRow(`
		SELECT id, name, type, enabled, dnssec_enabled, default_ttl,
			soa_mname, soa_rname, serial, refresh, retry, expire, minimum,
			transfer_policy, update_policy, acl, COALESCE(catalog, ''), created_at, updated_at
		FROM dns_zones WHERE id = ?
	`, id).Scan(
		&z.ID, &z.Name, &z.Type, &z.Enabled, &z.DNSSECEnabled, &z.DefaultTTL,
		&z.SOA_MName, &z.SOA_RName, &z.Serial, &z.Refresh, &z.Retry, &z.Expire, &z.Minimum,
		&transferPolicy, &updatePolicy, &aclJSON, &z.Catalog, &z.CreatedAt, &z.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("zone not found: %s", id)
	}
	if err != nil {
		return nil, fmt.Errorf("querying zone: %w", err)
	}

	if transferPolicy.Valid {
		z.TransferPolicy = transferPolicy.String
	}
	if updatePolicy.Valid {
		z.UpdatePolicy = updatePolicy.String
	}
	if aclJSON.Valid {
		z.ACL = parseZoneACL(aclJSON.String)
	}

	return &z, nil
}

// GetZoneByName retrieves a zone by name.
func (m *ZoneManager) GetZoneByName(name string) (*Zone, error) {
	if name == "" {
		return nil, fmt.Errorf("zone name is required")
	}
	if !strings.HasSuffix(name, ".") {
		name += "."
	}

	var z Zone
	var transferPolicy, updatePolicy, aclJSON sql.NullString
	err := m.db.QueryRow(`
		SELECT id, name, type, enabled, dnssec_enabled, default_ttl,
			soa_mname, soa_rname, serial, refresh, retry, expire, minimum,
			transfer_policy, update_policy, acl, COALESCE(catalog, ''), created_at, updated_at
		FROM dns_zones WHERE name = ?
	`, name).Scan(
		&z.ID, &z.Name, &z.Type, &z.Enabled, &z.DNSSECEnabled, &z.DefaultTTL,
		&z.SOA_MName, &z.SOA_RName, &z.Serial, &z.Refresh, &z.Retry, &z.Expire, &z.Minimum,
		&transferPolicy, &updatePolicy, &aclJSON, &z.Catalog, &z.CreatedAt, &z.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("zone not found: %s", name)
	}
	if err != nil {
		return nil, fmt.Errorf("querying zone: %w", err)
	}

	if transferPolicy.Valid {
		z.TransferPolicy = transferPolicy.String
	}
	if updatePolicy.Valid {
		z.UpdatePolicy = updatePolicy.String
	}
	if aclJSON.Valid {
		z.ACL = parseZoneACL(aclJSON.String)
	}

	return &z, nil
}

// ListZones returns a paginated list of zones.
func (m *ZoneManager) ListZones(filter ZoneFilter) ([]Zone, int64, error) {
	if filter.Page < 1 {
		filter.Page = 1
	}
	if filter.PageSize < 1 {
		filter.PageSize = 20
	}
	if filter.PageSize > 100 {
		filter.PageSize = 100
	}

	var conditions []string
	var args []interface{}
	if filter.Viewer != nil {
		where, params := filter.Viewer.viewPredicate("dns_zones.id")
		conditions = append(conditions, where)
		args = append(args, params...)
	}

	if filter.Type != "" {
		if filter.Type == "authoritative" {
			// Group pseudo-type: all zones that participate in authoritative
			// answers (excludes special allowed/blocked policy zones).
			conditions = append(conditions, "type IN ('primary','secondary','stub','forward')")
		} else {
			conditions = append(conditions, "type = ?")
			args = append(args, filter.Type)
		}
	}
	if filter.Enabled != nil {
		conditions = append(conditions, "enabled = ?")
		args = append(args, *filter.Enabled)
	}
	if filter.Name != "" {
		conditions = append(conditions, "name LIKE ?")
		args = append(args, "%"+filter.Name+"%")
	}

	whereClause := ""
	if len(conditions) > 0 {
		whereClause = "WHERE " + strings.Join(conditions, " AND ")
	}

	// Count total.
	var total int64
	countSQL := "SELECT COUNT(*) FROM dns_zones " + whereClause
	err := m.db.QueryRow(countSQL, args...).Scan(&total)
	if err != nil {
		return nil, 0, fmt.Errorf("counting zones: %w", err)
	}

	// Query page.
	offset := (filter.Page - 1) * filter.PageSize
	querySQL := fmt.Sprintf(`
		SELECT id, name, type, enabled, dnssec_enabled, default_ttl,
			soa_mname, soa_rname, serial, refresh, retry, expire, minimum,
			transfer_policy, update_policy, acl, COALESCE(catalog, ''), created_at, updated_at,
			(SELECT COUNT(*) FROM dns_records WHERE zone_id = dns_zones.id)
		FROM dns_zones %s
		ORDER BY name
		LIMIT ? OFFSET ?
	`, whereClause)

	queryArgs := append(args, filter.PageSize, offset)
	rows, err := m.db.Query(querySQL, queryArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("querying zones: %w", err)
	}
	defer rows.Close()

	var zones []Zone
	for rows.Next() {
		var z Zone
		var transferPolicy, updatePolicy, aclJSON sql.NullString
		if err := rows.Scan(
			&z.ID, &z.Name, &z.Type, &z.Enabled, &z.DNSSECEnabled, &z.DefaultTTL,
			&z.SOA_MName, &z.SOA_RName, &z.Serial, &z.Refresh, &z.Retry, &z.Expire, &z.Minimum,
			&transferPolicy, &updatePolicy, &aclJSON, &z.Catalog, &z.CreatedAt, &z.UpdatedAt,
			&z.RecordsCount,
		); err != nil {
			continue
		}
		if transferPolicy.Valid {
			z.TransferPolicy = transferPolicy.String
		}
		if updatePolicy.Valid {
			z.UpdatePolicy = updatePolicy.String
		}
		if aclJSON.Valid {
			z.ACL = parseZoneACL(aclJSON.String)
		}
		zones = append(zones, z)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterating zones: %w", err)
	}

	return zones, total, nil
}

// UpdateZone updates an existing zone.
func (m *ZoneManager) UpdateZone(id string, opts ZoneOptions) (*Zone, error) {
	if id == "" {
		return nil, fmt.Errorf("zone id is required")
	}

	// Verify zone exists.
	existing, err := m.GetZone(id)
	if err != nil {
		return nil, err
	}
	oldZoneName := existing.Name
	wasEnabled := existing.Enabled

	// Build update query dynamically.
	var setClauses []string
	var args []interface{}
	serialRelevantChanged := false

	if opts.Name != "" {
		name := strings.TrimSuffix(strings.ToLower(opts.Name), ".")
		name += "."
		if name != existing.Name {
			setClauses = append(setClauses, "name = ?")
			args = append(args, name)
			existing.Name = name
			serialRelevantChanged = true
		}
	}
	if opts.Type != "" {
		if !isValidZoneType(opts.Type) {
			return nil, fmt.Errorf("invalid zone type: %s", opts.Type)
		}
		setClauses = append(setClauses, "type = ?")
		args = append(args, opts.Type)
		serialRelevantChanged = serialRelevantChanged || existing.Type != opts.Type
		existing.Type = opts.Type
	}
	if opts.Enabled != nil {
		setClauses = append(setClauses, "enabled = ?")
		args = append(args, *opts.Enabled)
		existing.Enabled = *opts.Enabled
	}
	if opts.DNSSECEnabled != nil {
		setClauses = append(setClauses, "dnssec_enabled = ?")
		args = append(args, *opts.DNSSECEnabled)
		serialRelevantChanged = serialRelevantChanged || existing.DNSSECEnabled != *opts.DNSSECEnabled
		existing.DNSSECEnabled = *opts.DNSSECEnabled
	}
	if opts.DefaultTTL != nil {
		if err := validateRecordTTL(*opts.DefaultTTL); err != nil {
			return nil, fmt.Errorf("invalid default TTL: %w", err)
		}
		setClauses = append(setClauses, "default_ttl = ?")
		args = append(args, *opts.DefaultTTL)
		serialRelevantChanged = serialRelevantChanged || existing.DefaultTTL != *opts.DefaultTTL
		existing.DefaultTTL = *opts.DefaultTTL
	}
	if opts.SOA_MName != "" {
		soaMName := opts.SOA_MName
		if !strings.HasSuffix(soaMName, ".") {
			soaMName += "."
		}
		setClauses = append(setClauses, "soa_mname = ?")
		args = append(args, soaMName)
		serialRelevantChanged = serialRelevantChanged || existing.SOA_MName != soaMName
		existing.SOA_MName = soaMName
	}
	if opts.SOA_RName != "" {
		soaRName := opts.SOA_RName
		if !strings.HasSuffix(soaRName, ".") {
			soaRName += "."
		}
		setClauses = append(setClauses, "soa_rname = ?")
		args = append(args, soaRName)
		serialRelevantChanged = serialRelevantChanged || existing.SOA_RName != soaRName
		existing.SOA_RName = soaRName
	}
	if opts.Refresh != nil {
		if err := validateSOATimer("refresh", *opts.Refresh); err != nil {
			return nil, err
		}
		setClauses = append(setClauses, "refresh = ?")
		args = append(args, *opts.Refresh)
		serialRelevantChanged = serialRelevantChanged || existing.Refresh != *opts.Refresh
		existing.Refresh = *opts.Refresh
	}
	if opts.Retry != nil {
		if err := validateSOATimer("retry", *opts.Retry); err != nil {
			return nil, err
		}
		setClauses = append(setClauses, "retry = ?")
		args = append(args, *opts.Retry)
		serialRelevantChanged = serialRelevantChanged || existing.Retry != *opts.Retry
		existing.Retry = *opts.Retry
	}
	if opts.Expire != nil {
		if err := validateSOATimer("expire", *opts.Expire); err != nil {
			return nil, err
		}
		setClauses = append(setClauses, "expire = ?")
		args = append(args, *opts.Expire)
		serialRelevantChanged = serialRelevantChanged || existing.Expire != *opts.Expire
		existing.Expire = *opts.Expire
	}
	if opts.Minimum != nil {
		if err := validateRecordTTL(*opts.Minimum); err != nil {
			return nil, fmt.Errorf("invalid SOA minimum: %w", err)
		}
		setClauses = append(setClauses, "minimum = ?")
		args = append(args, *opts.Minimum)
		serialRelevantChanged = serialRelevantChanged || existing.Minimum != *opts.Minimum
		existing.Minimum = *opts.Minimum
	}
	if opts.TransferPolicy != "" {
		setClauses = append(setClauses, "transfer_policy = ?")
		args = append(args, opts.TransferPolicy)
		existing.TransferPolicy = opts.TransferPolicy
	}
	if opts.UpdatePolicy != "" {
		setClauses = append(setClauses, "update_policy = ?")
		args = append(args, opts.UpdatePolicy)
		existing.UpdatePolicy = opts.UpdatePolicy
	}
	if opts.ACL != nil {
		if !validQueryAccess(opts.ACL.QueryAccess) {
			return nil, fmt.Errorf("invalid query_access: %s", opts.ACL.QueryAccess)
		}
		setClauses = append(setClauses, "acl = ?")
		args = append(args, marshalZoneACL(opts.ACL))
		existing.ACL = opts.ACL
	}

	// Catalog membership changes (RFC 9432). opts.Catalog semantics:
	//   ""       not provided, keep current membership
	//   "-"|"none"  detach from the current catalog
	//   <name>   join/switch to the named catalog zone
	oldCatalog := existing.Catalog
	newCatalog := oldCatalog
	catalogChanged := false
	switch opts.Catalog {
	case "":
		// keep current
	case "-", "none":
		if oldCatalog != "" {
			setClauses = append(setClauses, "catalog = ''")
			existing.Catalog = ""
			newCatalog = ""
			catalogChanged = true
		}
	default:
		catalogName := strings.TrimSuffix(strings.ToLower(opts.Catalog), ".") + "."
		if catalogName != oldCatalog {
			if err := m.validateCatalogMembership(existing.Type, catalogName); err != nil {
				return nil, err
			}
			setClauses = append(setClauses, "catalog = ?")
			args = append(args, catalogName)
			existing.Catalog = catalogName
			newCatalog = catalogName
			catalogChanged = true
		}
	}

	if len(setClauses) == 0 {
		return existing, nil
	}

	setClauses = append(setClauses, "updated_at = datetime('now')")
	args = append(args, id)

	query := "UPDATE dns_zones SET " + strings.Join(setClauses, ", ") + " WHERE id = ?"
	tx, err := m.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("begin zone update transaction: %w", err)
	}
	defer tx.Rollback()
	beforeSOA, err := ReadSOAHistoryStateTx(tx, id)
	if err != nil {
		return nil, fmt.Errorf("reading SOA before zone update: %w", err)
	}
	changedCatalogs := map[string]struct{}{}
	if catalogChanged && oldCatalog != "" {
		changed, err := removeCatalogMembershipTx(tx, oldZoneName)
		if err != nil {
			return nil, fmt.Errorf("detaching catalog: %w", err)
		}
		for catalogID := range changed {
			changedCatalogs[catalogID] = struct{}{}
		}
	} else if oldZoneName != existing.Name && oldCatalog != "" {
		changedCatalogs, err = renameCatalogMemberTx(tx, oldZoneName, existing.Name)
		if err != nil {
			return nil, fmt.Errorf("updating catalog member name: %w", err)
		}
	}
	if catalogChanged && newCatalog != "" {
		catalogID, err := addCatalogMembershipTx(tx, newCatalog, existing.Name)
		if err != nil {
			return nil, fmt.Errorf("adding catalog membership: %w", err)
		}
		changedCatalogs[catalogID] = struct{}{}
	}
	if _, err := tx.Exec(query, args...); err != nil {
		return nil, fmt.Errorf("updating zone: %w", err)
	}
	if serialRelevantChanged {
		serial, err := bumpZoneSerialWithSOAStateTx(tx, id, beforeSOA)
		if err != nil {
			return nil, fmt.Errorf("bumping zone serial: %w", err)
		}
		if oldZoneName != existing.Name {
			if err := renameZoneRecordOwnersTx(tx, id, oldZoneName, existing.Name, serial); err != nil {
				return nil, fmt.Errorf("renaming zone record owners: %w", err)
			}
		}
		afterSOA := SOAHistoryState{
			Name: existing.Name, MName: existing.SOA_MName, RName: existing.SOA_RName,
			Serial: serial, TTL: existing.DefaultTTL,
			Refresh: existing.Refresh, Retry: existing.Retry, Expire: existing.Expire, Minimum: existing.Minimum,
		}
		if err := LogSOARecordTx(tx, id, serial, "add", afterSOA); err != nil {
			return nil, fmt.Errorf("journaling SOA change: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit zone update transaction: %w", err)
	}
	if serialRelevantChanged || len(changedCatalogs) > 0 {
		if rm := m.recordManagerForClone(); rm != nil {
			if serialRelevantChanged {
				rm.notifyPrimary(id)
			}
			for catalogID := range changedCatalogs {
				rm.notifyPrimary(catalogID)
			}
		}
	}

	// A disable is a revocation: stop answering before API success.
	if m.zoneStore != nil {
		if wasEnabled && opts.Enabled != nil && !*opts.Enabled {
			m.zoneStore.ReloadNow()
		} else {
			m.zoneStore.Reload()
		}
	}

	return m.GetZone(id)
}

// renameZoneRecordOwnersTx moves absolute owners under an old zone apex to the
// new apex in the caller's zone update transaction. Owners outside the zone
// are left intact. Each moved RR is recorded as a delete/add at the serial
// already allocated by that transaction.
func renameZoneRecordOwnersTx(tx *sql.Tx, zoneID, oldZoneName, newZoneName string, serial uint32) error {
	oldApex := strings.ToLower(dns.Fqdn(oldZoneName))
	newApex := strings.ToLower(dns.Fqdn(newZoneName))
	oldSuffix := "." + strings.TrimSuffix(oldApex, ".") + "."
	type ownerChange struct {
		id, oldName, newName, rtype, value string
		ttl, priority, weight, port, flag  int
		tag                                string
	}
	rows, err := tx.Query(`
		SELECT id, name, type, value, ttl, COALESCE(priority, 0),
			COALESCE(weight, 0), COALESCE(port, 0), COALESCE(flag, 0), COALESCE(tag, '')
		FROM dns_records WHERE zone_id = ?`, zoneID)
	if err != nil {
		return err
	}
	var changes []ownerChange
	for rows.Next() {
		var c ownerChange
		if err := rows.Scan(&c.id, &c.oldName, &c.rtype, &c.value, &c.ttl, &c.priority, &c.weight, &c.port, &c.flag, &c.tag); err != nil {
			rows.Close()
			return err
		}
		lower := strings.ToLower(dns.Fqdn(c.oldName))
		switch {
		case lower == oldApex:
			c.newName = newApex
		case strings.HasSuffix(lower, oldSuffix):
			prefix := lower[:len(lower)-len(oldSuffix)]
			c.newName = prefix + "." + strings.TrimSuffix(newApex, ".") + "."
		default:
			continue
		}
		if strings.EqualFold(c.oldName, c.newName) {
			continue
		}
		changes = append(changes, c)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, c := range changes {
		if _, err := tx.Exec(`UPDATE dns_records SET name = ?, updated_at = datetime('now') WHERE id = ?`, c.newName, c.id); err != nil {
			return err
		}
		if err := logChangeTx(tx, zoneID, serial, "delete", c.oldName, c.rtype, c.value, c.ttl, c.priority, c.weight, c.port, c.flag, c.tag); err != nil {
			return err
		}
		if err := logChangeTx(tx, zoneID, serial, "add", c.newName, c.rtype, c.value, c.ttl, c.priority, c.weight, c.port, c.flag, c.tag); err != nil {
			return err
		}
	}
	// Validate after every owner has moved so checks see the final name set,
	// not transient collisions with another owner that is also being renamed.
	for _, c := range changes {
		if err := validateCNAMEExclusivityTx(tx, zoneID, c.newName, c.rtype, c.value, c.id); err != nil {
			return fmt.Errorf("renamed owner %s violates CNAME exclusivity: %w", c.newName, err)
		}
	}
	return nil
}

// DeleteZone deletes a zone by ID.
func (m *ZoneManager) DeleteZone(id string) error {
	if id == "" {
		return fmt.Errorf("zone id is required")
	}

	// Verify zone exists.
	existing, err := m.GetZone(id)
	if err != nil {
		return err
	}

	// Use a transaction to ensure atomic deletion of records and zone.
	tx, err := m.db.Begin()
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer tx.Rollback()
	changedCatalogs := map[string]struct{}{}
	if existing.Catalog != "" {
		changed, err := removeCatalogMembershipTx(tx, existing.Name)
		if err != nil {
			return fmt.Errorf("detaching deleted zone from catalog: %w", err)
		}
		for catalogID := range changed {
			changedCatalogs[catalogID] = struct{}{}
		}
	}
	if existing.Type == string(ZoneTypeCatalog) {
		if _, err := tx.Exec("UPDATE dns_zones SET catalog = '', updated_at = datetime('now') WHERE catalog = ?", existing.Name); err != nil {
			return fmt.Errorf("detaching catalog members: %w", err)
		}
	}

	// Delete records first (cascade should handle this, but be explicit).
	if _, err := tx.Exec("DELETE FROM dns_records WHERE zone_id = ?", id); err != nil {
		return fmt.Errorf("deleting zone records: %w", err)
	}

	// Delete zone.
	if _, err := tx.Exec("DELETE FROM dns_zones WHERE id = ?", id); err != nil {
		return fmt.Errorf("deleting zone: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit transaction: %w", err)
	}
	if rm := m.recordManagerForClone(); rm != nil {
		for catalogID := range changedCatalogs {
			rm.notifyPrimary(catalogID)
		}
	}

	// Deleting a zone revokes every answer it served.
	if m.zoneStore != nil {
		m.zoneStore.ReloadNow()
	}

	return nil
}

// IncrementSerial increments the SOA serial for a zone.
// The read-modify-write runs inside a transaction guarded by a conditional
// UPDATE: two concurrent increments could otherwise compute the same new
// serial (violating SOA monotonicity), with the loser silently ignored.
func (m *ZoneManager) IncrementSerial(zoneID string) (uint32, error) {
	tx, err := m.db.Begin()
	if err != nil {
		return 0, fmt.Errorf("begin transaction: %w", err)
	}
	defer tx.Rollback()
	before, err := ReadSOAHistoryStateTx(tx, zoneID)
	if err != nil {
		return 0, fmt.Errorf("reading SOA before serial increment: %w", err)
	}

	// Get current serial.
	currentSerial := before.Serial

	// Use a serial that is always strictly greater than the current one.
	// We compare against the zone's own serial (not the global max) so that
	// concurrent updates to unrelated zones cannot block us, but we still
	// guarantee monotonic ordering for this zone.
	newSerial := m.generateSerialForZone(currentSerial)
	if newSerial <= currentSerial {
		newSerial = currentSerial + 1
	}

	result, err := tx.Exec(
		"UPDATE dns_zones SET serial = ?, updated_at = datetime('now') WHERE id = ? AND serial = ?",
		newSerial, zoneID, currentSerial)
	if err != nil {
		return 0, fmt.Errorf("updating serial: %w", err)
	}
	rows, _ := result.RowsAffected()
	if rows == 0 {
		// A concurrent writer changed the serial between our read and
		// write; report failure so the caller can retry.
		return 0, fmt.Errorf("serial changed concurrently, retry needed")
	}
	after := before
	after.Serial = newSerial
	if err := LogSOAChangeTx(tx, zoneID, newSerial, before, after); err != nil {
		return 0, fmt.Errorf("journaling serial increment: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("committing serial update: %w", err)
	}

	return newSerial, nil
}

// generateSerialForZone returns the next SOA serial in the YYYYMMDDNN format
// that is guaranteed to be greater than currentSerial. It uses the current
// UTC day as the high bits and starts the NN counter at 1; if today's
// serial has already been bumped past today*100+1, the counter is
// incremented above the per-zone current value. A persistence layer is not
// required: serial ordering is enforced by the "must be > currentSerial"
// check performed by the caller, which matches the behavior operators
// expect from a zone that has been reloaded after a crash.
func (m *ZoneManager) generateSerialForZone(currentSerial uint32) uint32 {
	return NextSerial(currentSerial)
}

func validateSOATimer(field string, value int) error {
	if value < 0 || uint64(value) > 4294967295 {
		return fmt.Errorf("invalid SOA %s: must be between 0 and 4294967295 seconds", field)
	}
	return nil
}

// NextSerial returns the next SOA serial in YYYYMMDDNN form that is strictly
// greater than currentSerial. It is shared by the zone manager and the RFC 2136
// dynamic update handler so that record edits and dynamic updates advance a
// single monotonic series per zone.
func NextSerial(currentSerial uint32) uint32 {
	now := time.Now().UTC()
	base := uint32(now.Year()*10000+int(now.Month())*100+now.Day()) * 100

	// New day: start the counter at 1.
	if currentSerial < base {
		return base + 1
	}

	// Same day: increment past the current value. The caller's
	// "newSerial <= currentSerial" check ensures the value is strictly
	// greater, so we do not need a separate table to track the counter.
	return currentSerial + 1
}

// isValidZoneType checks if a zone type is valid.
func isValidZoneType(t string) bool {
	for _, vt := range ValidZoneTypes {
		if string(vt) == t {
			return true
		}
	}
	return false
}

// generateSerial generates a DNS SOA serial number in YYYYMMDDNN format.
// The counter is persisted in the dns_zones table: a new day always
// restarts at 1, and within a day the serial is always strictly greater
// than the current maximum already issued. This avoids the well-known
// issue where two updates within the same day would otherwise share the
// same serial (because the previous implementation simply returned the
// current day's base + 1 regardless of how many updates had already
// been issued).
func generateSerial(db *sql.DB) uint32 {
	now := time.Now().UTC()
	base := uint32(now.Year()*10000+int(now.Month())*100+now.Day()) * 100

	if db == nil {
		// No database available: fall back to the day-only form.
		return base + 1
	}

	// Look up the largest serial that has been issued for the current
	// day. If we are past the first update of a new day, the day base
	// itself will be greater than every stored serial, so the SELECT
	// returns 0 and we start the counter at 1.
	var maxSerial uint32
	row := db.QueryRow("SELECT COALESCE(MAX(serial), 0) FROM dns_zones WHERE serial >= ? AND serial < ?", base, base+100)
	if err := row.Scan(&maxSerial); err != nil {
		// On error, fall back to base + 1 to avoid handing out a serial
		// that is clearly out of the day's range.
		return base + 1
	}
	if maxSerial < base {
		return base + 1
	}
	return maxSerial + 1
}

// validQueryAccess checks whether a QueryAccess mode is supported.
func validQueryAccess(q string) bool {
	switch q {
	case "", QueryAccessAllow, QueryAccessDeny, QueryAccessAllowOnlyPrivateNetworks:
		return true
	}
	return false
}

// CloneZone copies a zone (including all its records) under a new name.
// Technitium v13.5 parity. DNSSEC signing state is intentionally not
// copied: the clone starts unsigned and can be signed independently.
func (m *ZoneManager) CloneZone(id, newName string) (*Zone, error) {
	src, err := m.GetZone(id)
	if err != nil {
		return nil, err
	}
	if newName == "" {
		return nil, fmt.Errorf("new zone name is required")
	}

	newName = strings.TrimSuffix(strings.ToLower(newName), ".") + "."

	// Copy SOA/records with the new origin substituted for record names
	// that referenced the old zone apex.
	oldOrigin := strings.TrimSuffix(strings.ToLower(src.Name), ".")
	rewrite := func(name string) string {
		n := strings.ToLower(name)
		if oldOrigin != "" && n == oldOrigin {
			return newName
		}
		return name
	}

	clone, err := m.CreateZone(ZoneOptions{
		Name:           newName,
		Type:           src.Type,
		Enabled:        &src.Enabled,
		DefaultTTL:     &src.DefaultTTL,
		SOA_MName:      src.SOA_MName,
		SOA_RName:      src.SOA_RName,
		Refresh:        &src.Refresh,
		Retry:          &src.Retry,
		Expire:         &src.Expire,
		Minimum:        &src.Minimum,
		TransferPolicy: src.TransferPolicy,
		UpdatePolicy:   src.UpdatePolicy,
		ACL:            src.ACL,
	})
	if err != nil {
		return nil, err
	}

	// Copy records in bulk.
	records, _, err := m.recordsForClone(id)
	if err != nil {
		return nil, err
	}
	if len(records) > 0 {
		if rm := m.recordManagerForClone(); rm != nil {
			opts := make([]RecordOptions, 0, len(records))
			for _, r := range records {
				enabled := r.Enabled
				ttl := r.TTL
				opts = append(opts, RecordOptions{
					Name:    rewrite(r.Name),
					Type:    r.Type,
					Value:   r.Value,
					TTL:     &ttl,
					Enabled: &enabled,
					Comment: r.Comment,
					Tags:    r.Tags,
					Owner:   r.Owner,
				})
			}
			if _, err := rm.BatchCreateRecords(clone.ID, opts); err != nil {
				return nil, fmt.Errorf("cloning records: %w", err)
			}
		}
	}

	if m.zoneStore != nil {
		m.zoneStore.Reload()
	}
	return clone, nil
}

// recordsForClone loads every record of a zone without pagination.
func (m *ZoneManager) recordsForClone(zoneID string) ([]Record, int64, error) {
	return m.listAllRecords(zoneID)
}

// recordManagerForClone resolves the RecordManager singleton from the
// package-level registry (set at bootstrap) to avoid a circular
// dependency between ZoneManager and RecordManager constructors.
func (m *ZoneManager) recordManagerForClone() *RecordManager {
	return sharedRecordManager
}

// ConvertZoneType changes the zone's type in place. Only conversions
// between standard authoritative types (primary/secondary/stub/forward)
// are permitted; special allowed/blocked zones are fixed.
func (m *ZoneManager) ConvertZoneType(id, newType string) (*Zone, error) {
	if !isValidZoneType(newType) {
		return nil, fmt.Errorf("invalid zone type: %s", newType)
	}
	if newType == "allowed" || newType == "blocked" {
		return nil, fmt.Errorf("cannot convert to special zone type: %s", newType)
	}

	z, err := m.GetZone(id)
	if err != nil {
		return nil, err
	}
	if z.Type == "allowed" || z.Type == "blocked" {
		return nil, fmt.Errorf("special zone types cannot be converted")
	}
	if z.Type == string(ZoneTypeCatalog) || newType == string(ZoneTypeCatalog) {
		return nil, fmt.Errorf("catalog zones cannot be type-converted")
	}
	if z.Type == newType {
		return z, nil
	}

	tx, err := m.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("begin zone type conversion: %w", err)
	}
	defer tx.Rollback()
	beforeSOA, err := ReadSOAHistoryStateTx(tx, id)
	if err != nil {
		return nil, fmt.Errorf("reading SOA before zone type conversion: %w", err)
	}
	if _, err := tx.Exec(`UPDATE dns_zones SET type = ?, updated_at = datetime('now') WHERE id = ?`, newType, id); err != nil {
		return nil, fmt.Errorf("converting zone: %w", err)
	}
	serial, err := bumpZoneSerialTx(tx, id)
	if err != nil {
		return nil, fmt.Errorf("bumping zone serial after type conversion: %w", err)
	}
	afterSOA := beforeSOA
	afterSOA.Serial = serial
	if err := LogSOARecordTx(tx, id, serial, "add", afterSOA); err != nil {
		return nil, fmt.Errorf("journaling SOA after zone type conversion: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit zone type conversion: %w", err)
	}
	if rm := m.recordManagerForClone(); rm != nil {
		rm.notifyPrimary(id)
	}

	if m.zoneStore != nil {
		m.zoneStore.Reload()
	}
	return m.GetZone(id)
}

// sharedRecordManager is registered at bootstrap so ZoneManager.CloneZone
// can copy records without a constructor dependency cycle.
var sharedRecordManager *RecordManager

// RegisterSharedRecordManager records the process-wide RecordManager.
func RegisterSharedRecordManager(rm *RecordManager) {
	sharedRecordManager = rm
}

// listAllRecords loads every record of a zone without pagination.
func (m *ZoneManager) listAllRecords(zoneID string) ([]Record, int64, error) {
	rows, err := m.db.Query(`
		SELECT id, zone_id, name, type, value, ttl, priority, weight, port,
			COALESCE(tag, ''), COALESCE(flag, 0), enabled, COALESCE(comment, ''),
			COALESCE(tags, ''), COALESCE(owner, ''), expires_at, created_at, updated_at
		FROM dns_records WHERE zone_id = ? ORDER BY name`, zoneID)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var records []Record
	for rows.Next() {
		var r Record
		var expiresAt sql.NullTime
		if err := rows.Scan(&r.ID, &r.ZoneID, &r.Name, &r.Type, &r.Value, &r.TTL,
			&r.Priority, &r.Weight, &r.Port, &r.Tag, &r.Flag, &r.Enabled,
			&r.Comment, &r.Tags, &r.Owner, &expiresAt, &r.CreatedAt, &r.UpdatedAt); err != nil {
			continue
		}
		if expiresAt.Valid {
			t := expiresAt.Time
			r.ExpiresAt = &t
		}
		records = append(records, r)
	}
	return records, int64(len(records)), nil
}
