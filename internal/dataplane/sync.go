package dataplane

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"hash"
	"log/slog"
	"sort"
	"strings"
	"time"
)

// Domain is a replication group: the set of tables one data plane copies, and
// the control-plane counter that says when that copy is stale.
type Domain string

const (
	// DomainDHCP is the DHCP data plane's configuration.
	DomainDHCP Domain = "dhcp"
	// DomainDNS is the DNS data plane's zones and records.
	DomainDNS Domain = "dns"
	// DomainLeases is the lease replica, which the DNS side needs to answer
	// "does the binding behind this record still exist?".
	//
	// Separate from DomainDHCP because lease churn and scope configuration have
	// nothing to do with each other, and a DNS process has no use for scopes
	// changing at the rate clients renew.
	DomainLeases Domain = "leases"
	// DomainFacts is the unified facts inbox replica: the lease plane's
	// durable facts, relayed into the control inbox and replicated here so a
	// DNS process can project lease-driven record changes from the unified
	// chain. It is a log, not configuration.
	DomainFacts Domain = "facts"
)

// replaceMode says how a replica table is brought up to date.
type replaceMode int

const (
	// replaceWhole clears the table and loads the incoming rows. This is for
	// configuration, which the control plane authors in full: anything absent
	// from the incoming set was deleted there.
	replaceWhole replaceMode = iota

	// replaceControlAuthored replaces only the rows the control plane authored,
	// leaving the rows this plane authored exactly as they are. They are not in
	// the control plane's gift: they are this plane's answer to the leases it
	// served and the updates it accepted, and a configuration change elsewhere
	// must not withdraw them.
	replaceControlAuthored

	// appendNewer adds rows the store has not seen, keyed and ordered by key.
	//
	// This is for a log. Replacing a log wholesale would be wrong twice over:
	// it would discard the consumer's own state on rows already delivered, and
	// it would re-deliver the whole history on every pass.
	appendNewer
)

// table is one replicated table: its name, the columns carried across, and how
// the copy is applied.
//
// Parent tables come first. The copy applies them in slice order so that a
// child row never references a parent that has not landed yet, which is the
// constraint the foreign keys would otherwise have enforced.
type table struct {
	name    string
	columns []string
	mode    replaceMode
	// key is the column that identifies a row: the conflict target of an
	// upsert, the name used to keep protected rows, and the ordering column of
	// an append-only table.
	key string
}

var dhcpTables = []table{
	{name: "dhcp_scopes", key: "id", mode: replaceWhole, columns: []string{
		"id", "name", "interface", "subnet", "start_ip", "end_ip", "subnet_mask",
		"router", "dns_servers", "ntp_servers", "domain_name", "lease_time",
		"max_lease_time", "enabled", "ping_check_enabled", "dns_updates",
		"comment", "created_at", "updated_at",
	}},
	{name: "dhcp_reservations", key: "id", mode: replaceWhole, columns: []string{
		"id", "scope_id", "ip_address", "mac_address", "hostname", "description",
		"enabled", "created_at", "updated_at",
	}},
	{name: "dhcp_reservation_identity", key: "reservation_id", mode: replaceWhole, columns: []string{
		"reservation_id", "scope_id", "identity_type", "client_key", "ip_address", "enabled", "created_at",
	}},
	{name: "dhcp_options", key: "id", mode: replaceWhole, columns: []string{
		"id", "scope_id", "reservation_id", "code", "value", "priority",
		"created_at", "updated_at",
	}},
	// DHCP needs this small IPAM projection to stamp durable lease facts with
	// their address space without querying the control database on ACK.
	{name: "ipam_subnets", key: "id", mode: replaceWhole, columns: []string{
		"id", "space_id", "cidr",
	}},
}

var dnsTables = []table{
	{name: "dns_views", key: "id", mode: replaceWhole, columns: []string{
		"id", "name", "source_cidrs", "priority", "revision",
	}},
	{name: "dns_zones", key: "id", mode: replaceWhole, columns: []string{
		"id", "name", "type", "enabled", "dnssec_enabled", "default_ttl",
		"soa_mname", "soa_rname", "serial", "refresh", "retry", "expire",
		"minimum", "transfer_policy", "update_policy", "acl", "catalog",
		"nsec3_iterations", "nsec3_salt", "nsec3_optout", "last_sync_at",
		"last_sync_attempt_at", "sync_failure_count", "created_at", "updated_at", "view_id",
	}},
	// Records are the one table with two authors, so they are the one table
	// that is not replaced wholesale. See replaceControlAuthored.
	{name: "dns_records", key: "id", mode: replaceControlAuthored, columns: []string{
		"id", "zone_id", "name", "type", "value", "ttl", "priority", "weight",
		"port", "enabled", "comment", "tags", "tag", "flag", "owner", "owner_ref",
		"owner_generation", "expires_at", "authored_locally", "created_at", "updated_at",
	}},
	// The AXFR/IXFR handler reads this table from the store it serves from.
	// Without it, a DNS data plane would deny every transfer (the query fails
	// on a missing table) even though the control database has the grants.
	{name: "dns_zone_transfer", key: "id", mode: replaceWhole, columns: []string{
		"id", "zone_id", "allowed_cidr", "tsig_key_name", "created_at",
	}},
	// RRSIGs are minted on the query path from the data-plane copy of the
	// keys. Private keys stay encrypted at rest; no FK so the wholesale
	// dns_zones replacement cannot cascade them away.
	{name: "dns_dnssec_keys", key: "id", mode: replaceWhole, columns: []string{
		"id", "zone_id", "key_type", "algorithm", "public_key",
		"private_key_ciphertext", "key_tag", "enabled", "created_at",
	}},
	// The RFC 2136 update handler checks these policies on the query path,
	// from dnsDataDB. Without the projection the query fails and every
	// signed UPDATE is refused.
	{name: "dns_dynamic_update_policies", key: "id", mode: replaceWhole, columns: []string{
		"id", "zone_id", "name", "pattern", "action", "tsig_key_name",
		"enabled", "created_at", "updated_at",
	}},
}

// factsTables carries the unified facts inbox copy. Only the producer-owned
// payload travels: status, attempts, next_attempt_at and last_error are the
// consumer's own state, and overwriting them with another process's view would
// reset a retry counter or mark an unconsumed fact done.
var factsTables = []table{
	{name: "dhcp_ipam_observation_events", key: "id", mode: appendNewer, columns: []string{
		"id", "event_id", "version", "entity", "action", "generation",
		"sequence", "source", "occurred_at", "payload_version", "payload", "created_at",
	}},
}

var leaseTables = []table{
	{name: "dhcp_leases", key: "id", mode: replaceWhole, columns: []string{
		"id", "scope_id", "ip_address", "mac_address", "hostname", "client_id",
		"lease_start", "lease_end", "status", "last_seen", "generation",
	}},
}

// TablesFor returns the replicated tables of a domain.
func TablesFor(d Domain) []table {
	switch d {
	case DomainDHCP:
		return dhcpTables
	case DomainDNS:
		return dnsTables
	case DomainFacts:
		return factsTables
	case DomainLeases:
		return leaseTables
	default:
		return nil
	}
}

// Replicator copies control-plane configuration into a data-plane store.
//
// The control database is only ever read here, and it is held as an ordinary
// handle: when it is unreachable every method returns an error and the caller
// retries on the next tick, which is exactly what a data plane is supposed to
// do while its management process is down.
type Replicator struct {
	control *sql.DB
	store   *Store
}

// NewReplicator builds a replicator from a control-plane handle and a store.
// The control handle may be nil, in which case every sync reports
// ErrControlUnavailable.
func NewReplicator(control *sql.DB, store *Store) *Replicator {
	return &Replicator{control: control, store: store}
}

// ErrControlUnavailable is returned when the control database could not be
// reached. It is not a reason to stop serving: it is a reason to keep serving
// from the copy already in the store.
var ErrControlUnavailable = fmt.Errorf("control database unavailable")

// SyncResult reports what one sync pass did.
type SyncResult struct {
	// Applied is true when the store was rewritten. A sync that finds the
	// revision and projection unchanged does no work at all: no table scan, no
	// transaction, no lock on the store the request path is using.
	Applied bool
	// Revision is the control revision the store now reflects.
	Revision int64
	// Rows copied across all tables, for logging and for the probe.
	Rows int
	// RetainedScopes names scopes that the control plane has removed but the
	// data plane is still serving because it holds leases in them. It is
	// reported rather than swallowed: an operator deleting a scope that is in
	// use needs to know the deletion did not take.
	RetainedScopes []string
	// DroppedLeases counts leases removed because their scope no longer
	// exists. It replaces the cascade the control database used to perform.
	DroppedLeases int
	// ChangedPrimaryZones lists primary zones whose served SOA or RRsets
	// changed as a result of this DNS replica transaction.
	ChangedPrimaryZones []string
	// Duration of the pass.
	Duration time.Duration
}

// projectionVersion changes when a local replica needs additional fields
// from an unchanged control revision. Version zero predates this marker.
func (d Domain) projectionVersion() int {
	if d == DomainDNS {
		return 1 // Zone view IDs and their source selectors.
	}
	return 0
}

// Sync copies a domain when the control revision or the local projection changes.
func (r *Replicator) Sync(ctx context.Context, d Domain) (SyncResult, error) {
	var res SyncResult
	if r.control == nil {
		return res, ErrControlUnavailable
	}
	started := time.Now()
	defer func() { res.Duration = time.Since(started) }()

	tables := TablesFor(d)
	if len(tables) == 0 {
		return res, fmt.Errorf("dataplane: unknown replication domain %q", d)
	}

	local, current, err := r.localRevision(d)
	if err != nil {
		return res, err
	}

	// Read the revision and every table inside one read transaction.
	//
	// Each QueryContext on a pool may take a different connection and observe a
	// different commit, so a publish landing between two reads would produce a
	// configuration that never existed on the control plane -- some tables from
	// revision N, some from N+1 -- which would then be applied atomically and
	// stamped as a complete N, with the LKG marker making the mix unprovable
	// afterwards. The cross-node copy path opens a read transaction for exactly
	// this reason; the local sync needs the same guarantee.
	//
	// The transaction is closed before the store transaction opens: holding the
	// store's single connection while waiting on the control database would stall
	// every DHCP request behind a management-plane read.
	readTx, err := r.control.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return res, fmt.Errorf("%w: opening a snapshot read: %v", ErrControlUnavailable, err)
	}
	defer readTx.Rollback()

	remote, err := controlRevisionTx(ctx, readTx, d)
	if err != nil {
		return res, err
	}
	res.Revision = remote
	if current && remote == local {
		return res, nil
	}

	rows := make(map[string][][]interface{}, len(tables))
	for _, t := range tables {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		got, err := readAllTx(ctx, readTx, t)
		if err != nil {
			return res, err
		}
		rows[t.name] = got
	}
	// Release the control read before touching the store.
	if err := readTx.Rollback(); err != nil && err != sql.ErrTxDone {
		return res, fmt.Errorf("dataplane: closing the snapshot read: %w", err)
	}

	applied, retained, dropped, changedZones, err := r.apply(d, tables, rows, remote)
	if err != nil {
		r.recordError(d, err)
		return res, err
	}
	res.Applied = applied
	res.RetainedScopes = retained
	res.DroppedLeases = dropped
	res.ChangedPrimaryZones = changedZones
	for _, got := range rows {
		res.Rows += len(got)
	}
	return res, nil
}

func (r *Replicator) localRevision(d Domain) (revision int64, current bool, err error) {
	var version int
	err = r.store.QueryRow(
		`SELECT source_revision, projection_version FROM dataplane_sync_state WHERE domain = ?`, string(d)).Scan(&revision, &version)
	if err == sql.ErrNoRows {
		return 0, d.projectionVersion() == 0, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("dataplane: reading local %s revision: %w", d, err)
	}
	return revision, version == d.projectionVersion(), nil
}

// readAll materialises a control-plane table. The cursor is fully drained and
// closed before the next statement runs: SQLite runs on a single connection per
// handle, and issuing another statement while a cursor is open waits on the
// connection that cursor holds -- with no error and no timeout.
// controlRevisionTx reads the domain's revision on an open transaction, so the
// value and the rows read beside it come from the same commit.
func controlRevisionTx(ctx context.Context, tx *sql.Tx, d Domain) (int64, error) {
	var rev int64
	err := tx.QueryRowContext(ctx, `SELECT revision FROM dataplane_revision WHERE domain = ?`, string(d)).Scan(&rev)
	if err != nil {
		if isUnavailable(err) || err == sql.ErrNoRows {
			return 0, fmt.Errorf("%w: reading the %s revision: %v", ErrControlUnavailable, d, err)
		}
		return 0, fmt.Errorf("dataplane: reading the %s revision: %w", d, err)
	}
	return rev, nil
}

// readAllTx is readAll on an open transaction.
func readAllTx(ctx context.Context, tx *sql.Tx, t table) ([][]interface{}, error) {
	query := fmt.Sprintf("SELECT %s FROM %s", strings.Join(t.columns, ", "), t.name)
	if t.name == "ipam_subnets" {
		query += " WHERE lifecycle_state = 'active'"
	}
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("%w: reading %s: %v", ErrControlUnavailable, t.name, err)
	}
	defer rows.Close()

	var out [][]interface{}
	for rows.Next() {
		vals := make([]interface{}, len(t.columns))
		ptrs := make([]interface{}, len(t.columns))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, fmt.Errorf("dataplane: scanning %s: %w", t.name, err)
		}
		out = append(out, vals)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%w: reading %s: %v", ErrControlUnavailable, t.name, err)
	}
	return out, nil
}

func readAll(ctx context.Context, db *sql.DB, t table) ([][]interface{}, error) {
	query := fmt.Sprintf("SELECT %s FROM %s", strings.Join(t.columns, ", "), t.name)
	// The data-plane projection keeps only id/space_id/cidr, so retired
	// parents must be excluded at the source. Otherwise a retired IPAM subnet
	// would keep answering DHCP fact-to-space lookups after its API delete.
	if t.name == "ipam_subnets" {
		query += " WHERE lifecycle_state = 'active'"
	}
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("%w: reading %s: %v", ErrControlUnavailable, t.name, err)
	}
	defer rows.Close()

	var out [][]interface{}
	for rows.Next() {
		vals := make([]interface{}, len(t.columns))
		ptrs := make([]interface{}, len(t.columns))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, fmt.Errorf("dataplane: scanning %s: %w", t.name, err)
		}
		out = append(out, vals)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%w: reading %s: %v", ErrControlUnavailable, t.name, err)
	}
	return out, nil
}

// apply rewrites the replica inside one transaction on the store.
// projectFencedAddresses replaces the lease store's copy of the addresses IPAM
// has fenced off. The read is a plain SELECT on the control database: the fenced
// set is small, and a set membership test is what the allocator needs, so the
// rows are materialised here and the store table is replaced wholesale.
//
// A control database without IPAM (the table does not exist) means "nothing is
// fenced", which is the truth for a v6-only or non-IPAM deployment, so the
// absence is treated as an empty set rather than a failure.
func (r *Replicator) projectFencedAddresses(tx *sql.Tx) error {
	rows, err := r.control.Query(`
		SELECT ip_address, status, subnet_id FROM ipam_addresses
		WHERE status IN ('gateway', 'excluded', 'reserved', 'static', 'conflict')`)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			if _, err := tx.Exec(`DELETE FROM ipam_fenced_addresses`); err != nil {
				return fmt.Errorf("dataplane: clearing the IPAM fence projection: %w", err)
			}
			return nil
		}
		return fmt.Errorf("dataplane: reading fenced IPAM addresses: %w", err)
	}
	defer rows.Close()

	type fencedRow struct{ ip, status, subnet string }
	var out []fencedRow
	for rows.Next() {
		var f fencedRow
		var subnet sql.NullString
		if err := rows.Scan(&f.ip, &f.status, &subnet); err != nil {
			return fmt.Errorf("dataplane: scanning a fenced address: %w", err)
		}
		f.subnet = subnet.String
		out = append(out, f)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("dataplane: reading fenced IPAM addresses: %w", err)
	}

	if _, err := tx.Exec(`DELETE FROM ipam_fenced_addresses`); err != nil {
		return fmt.Errorf("dataplane: clearing the IPAM fence projection: %w", err)
	}
	for _, f := range out {
		if _, err := tx.Exec(`
			INSERT INTO ipam_fenced_addresses (ip_address, status, subnet_id)
			VALUES (?, ?, ?)`, f.ip, f.status, f.subnet); err != nil {
			return fmt.Errorf("dataplane: projecting the IPAM fence for %s: %w", f.ip, err)
		}
	}
	return nil
}

func (r *Replicator) apply(d Domain, tables []table, rows map[string][][]interface{}, revision int64) (
	applied bool, retained []string, dropped int, changedPrimaryZones []string, err error,
) {
	tx, err := r.store.Begin()
	if err != nil {
		return false, nil, 0, nil, fmt.Errorf("dataplane: begin %s sync: %w", d, err)
	}
	defer func() { _ = tx.Rollback() }()
	var beforePrimaryZones map[string]primaryZoneSnapshot
	if d == DomainDNS {
		beforePrimaryZones, err = snapshotPrimaryZones(tx)
		if err != nil {
			return false, nil, 0, nil, fmt.Errorf("dataplane: snapshotting served zones before sync: %w", err)
		}
	}

	// A scope the control plane has removed, but which still has leases here,
	// is kept. Deleting it would leave clients holding addresses the server can
	// no longer answer for, and the cascade that used to make this safe lives
	// in the database the leases no longer reside in.
	var keepScopes = map[string]bool{}
	if d == DomainDHCP {
		keepScopes, err = r.protectedScopes(tx, rows["dhcp_scopes"])
		if err != nil {
			return false, nil, 0, nil, err
		}
	}

	for _, t := range tables {
		if err := applyTable(tx, t, rows[t.name], keepScopes); err != nil {
			return false, nil, 0, nil, err
		}
	}

	if d == DomainDHCP {
		dropped, err = dropOrphanLeases(tx)
		if err != nil {
			return false, nil, 0, nil, err
		}
		// Project the addresses IPAM has fenced off into the lease store.
		//
		// The allocator's availability query reads this store and nothing else;
		// ipam_addresses lives in the control database and carries the only
		// record that an address is a gateway, excluded, reserved, static or in
		// conflict. Without this projection the two sides never speak and the
		// disagreement was reported after a client already had the address.
		if err := r.projectFencedAddresses(tx); err != nil {
			return false, nil, 0, nil, err
		}
	}

	// Re-apply the serials this store has bumped and not yet published.
	//
	// The zone row is replaced wholesale, so a serial this store moved -- a
	// dynamic update, an inbound transfer -- comes back as the control plane's
	// older value. Left there, the store would advertise a number it has
	// already advertised, every secondary would conclude the zone had not
	// changed, and a real edit would never be transferred. The pending marker
	// holds the value to restore; this is where it is honoured.
	if d == DomainDNS {
		if err := reapplyLocalSerials(tx); err != nil {
			return false, nil, 0, nil, err
		}
		afterPrimaryZones, err := snapshotPrimaryZones(tx)
		if err != nil {
			return false, nil, 0, nil, fmt.Errorf("dataplane: snapshotting served zones after sync: %w", err)
		}
		changedPrimaryZones = changedZoneNames(beforePrimaryZones, afterPrimaryZones)
	}

	if _, err := tx.Exec(`
		INSERT INTO dataplane_sync_state (domain, source_revision, projection_version, synced_at, last_error)
		VALUES (?, ?, ?, datetime('now'), '')
		ON CONFLICT(domain) DO UPDATE SET
			source_revision    = excluded.source_revision,
			projection_version = excluded.projection_version,
			synced_at          = excluded.synced_at,
			last_error         = ''`, string(d), revision, d.projectionVersion()); err != nil {
		return false, nil, 0, nil, fmt.Errorf("dataplane: recording the %s revision: %w", d, err)
	}

	// LKG stamp (D-14): the last-known-good revision and the instant it was
	// made durable, written in the SAME transaction as the configuration rows.
	// This is what lets a node prove the local copy it serves when the control
	// plane is unreachable is a complete, committed revision rather than a
	// half-applied one.
	if err := writeLKG(tx, d, revision); err != nil {
		return false, nil, 0, nil, err
	}

	if err := tx.Commit(); err != nil {
		return false, nil, 0, nil, fmt.Errorf("dataplane: commit %s sync: %w", d, err)
	}
	for id := range keepScopes {
		retained = append(retained, id)
	}
	sortStrings(retained)
	return true, retained, dropped, changedPrimaryZones, nil
}

type primaryZoneSnapshot struct {
	name   string
	hasher hash.Hash
	digest string
}

// snapshotPrimaryZones fingerprints only data that affects the authoritative
// answer or the zone's SOA. It runs inside the replica transaction, so the
// before and after views bracket one atomic configuration apply.
func snapshotPrimaryZones(tx *sql.Tx) (map[string]primaryZoneSnapshot, error) {
	rows, err := tx.Query(`
		SELECT id, name, enabled, default_ttl, soa_mname, soa_rname, serial,
			refresh, retry, expire, minimum
		FROM dns_zones WHERE type = 'primary' ORDER BY id`)
	if err != nil {
		return nil, err
	}
	zones := make(map[string]primaryZoneSnapshot)
	for rows.Next() {
		var id, name, soaMName, soaRName string
		var enabled bool
		var defaultTTL, refresh, retry, expire, minimum int64
		var serial int64
		if err := rows.Scan(&id, &name, &enabled, &defaultTTL, &soaMName, &soaRName,
			&serial, &refresh, &retry, &expire, &minimum); err != nil {
			rows.Close()
			return nil, err
		}
		h := sha256.New()
		for _, value := range []string{id, name, fmt.Sprint(enabled), fmt.Sprint(defaultTTL),
			soaMName, soaRName, fmt.Sprint(serial), fmt.Sprint(refresh), fmt.Sprint(retry),
			fmt.Sprint(expire), fmt.Sprint(minimum)} {
			writeSnapshotField(h, value)
		}
		zones[id] = primaryZoneSnapshot{name: name, hasher: h}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}

	rows, err = tx.Query(`
		SELECT r.zone_id, r.name, r.type, r.value, r.ttl,
			COALESCE(r.priority, 0), COALESCE(r.weight, 0), COALESCE(r.port, 0),
			COALESCE(r.tag, ''), COALESCE(r.flag, 0), COALESCE(r.expires_at, '')
		FROM dns_records r JOIN dns_zones z ON z.id = r.zone_id
		WHERE z.type = 'primary' AND z.enabled = 1 AND r.enabled = 1
		  AND (r.expires_at IS NULL OR r.expires_at > datetime('now'))
		ORDER BY r.zone_id, r.name, r.type, r.value, r.ttl, r.priority,
			r.weight, r.port, r.tag, r.flag, r.expires_at`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var zoneID, name, rtype, value, tag, expires string
		var ttl, priority, weight, port, flag int64
		if err := rows.Scan(&zoneID, &name, &rtype, &value, &ttl, &priority, &weight,
			&port, &tag, &flag, &expires); err != nil {
			rows.Close()
			return nil, err
		}
		zone, ok := zones[zoneID]
		if !ok {
			continue
		}
		for _, field := range []string{name, rtype, value, fmt.Sprint(ttl), fmt.Sprint(priority),
			fmt.Sprint(weight), fmt.Sprint(port), tag, fmt.Sprint(flag), expires} {
			writeSnapshotField(zone.hasher, field)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	for id, zone := range zones {
		zone.digest = hex.EncodeToString(zone.hasher.Sum(nil))
		zone.hasher = nil
		zones[id] = zone
	}
	return zones, nil
}

func writeSnapshotField(h hash.Hash, value string) {
	_, _ = fmt.Fprintf(h, "%d:", len(value))
	_, _ = h.Write([]byte(value))
}

func changedZoneNames(before, after map[string]primaryZoneSnapshot) []string {
	ids := make(map[string]struct{}, len(before)+len(after))
	for id := range before {
		ids[id] = struct{}{}
	}
	for id := range after {
		ids[id] = struct{}{}
	}
	changed := make(map[string]struct{})
	for id := range ids {
		oldZone, hadOld := before[id]
		newZone, hasNew := after[id]
		if hadOld && hasNew && oldZone.digest == newZone.digest {
			continue
		}
		if hadOld && oldZone.name != "" {
			changed[oldZone.name] = struct{}{}
		}
		if hasNew && newZone.name != "" {
			changed[newZone.name] = struct{}{}
		}
	}
	names := make([]string, 0, len(changed))
	for name := range changed {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// protectedScopes reports the incoming scopes that must not be removed because
// the store still holds leases in them.
func (r *Replicator) protectedScopes(tx *sql.Tx, incoming [][]interface{}) (map[string]bool, error) {
	// Column 0 of dhcp_scopes is id.
	keep := map[string]bool{}
	for _, row := range incoming {
		if len(row) == 0 {
			continue
		}
		id, _ := row[0].(string)
		if id != "" {
			keep[id] = true
		}
	}

	held, err := scopesWithHeldLeases(tx)
	if err != nil {
		return nil, err
	}
	protected := map[string]bool{}
	for _, id := range held {
		if !keep[id] {
			protected[id] = true
		}
	}
	return protected, nil
}

func scopesWithHeldLeases(tx *sql.Tx) ([]string, error) {
	rows, err := tx.Query(
		`SELECT DISTINCT scope_id FROM dhcp_leases WHERE status IN ('active', 'offered', 'conflict')`)
	if err != nil {
		return nil, fmt.Errorf("dataplane: listing scopes with leases: %w", err)
	}
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	return out, nil
}

// applyTable brings one replica table up to date according to its own rule.
func applyTable(tx *sql.Tx, t table, incoming [][]interface{}, keep map[string]bool) error {
	switch t.mode {
	case appendNewer:
		return appendNewerRows(tx, t, incoming)
	case replaceControlAuthored:
		return replaceControlAuthoredRows(tx, t, incoming)
	default:
		return replaceTable(tx, t, incoming, keep)
	}
}

// replaceTable clears a replica table and loads the incoming rows.
//
// keep names rows the caller has decided must survive even though they are
// absent from the incoming set; they are re-inserted from the row already in
// the store so a scope being served is not dropped and recreated under the
// leases pointing at it.
func replaceTable(tx *sql.Tx, t table, incoming [][]interface{}, keep map[string]bool) error {
	if err := deleteTable(tx, t, keep); err != nil {
		return err
	}
	return insertRowsInto(tx, t, incoming)
}

// replaceControlAuthoredRows brings the control plane's rows of a two-author
// table up to date and leaves this plane's own exactly as they are.
//
// Both filters are load-bearing, and they are the whole reason this mode
// exists:
//
//   - The delete must not touch a locally authored row. Without that, any
//     configuration change anywhere -- one operator renaming one zone -- would
//     withdraw every name this process is currently answering for.
//   - The insert must not carry a locally authored row back in. The control
//     database's copy of one is a reporting artifact, and it lags: a record
//     this process has already withdrawn on a teardown can still be sitting
//     there, and re-inserting it would publish a name no binding justifies.
//
// The invariant this leaves is worth stating plainly:
//
//	the table holds the control plane's rows, freshly copied, plus this
//	plane's own rows, untouched.
func replaceControlAuthoredRows(tx *sql.Tx, t table, incoming [][]interface{}) error {
	if _, err := tx.Exec(
		fmt.Sprintf("DELETE FROM %s WHERE authored_locally = 0", t.name)); err != nil {
		return fmt.Errorf("dataplane: clearing the control-authored rows of %s: %w", t.name, err)
	}

	at, err := columnIndex(t, "authored_locally")
	if err != nil {
		return err
	}
	keep := make([][]interface{}, 0, len(incoming))
	for _, row := range incoming {
		if isLocallyAuthored(row[at]) {
			continue
		}
		keep = append(keep, row)
	}
	return insertRowsInto(tx, t, keep)
}

// appendNewerRows adds the log entries the store has not seen.
//
// The high-water mark is read from the table itself rather than kept in
// dataplane_meta, so it cannot fall out of step with the rows it describes: a
// store restored from a backup brings back both or neither.
//
// Note what is deliberately absent: there is no delete. An entry the control
// database no longer has is one this store has already applied, and "the row is
// gone" must not be replayed as "undo the change".
func appendNewerRows(tx *sql.Tx, t table, incoming [][]interface{}) error {
	if len(incoming) == 0 {
		return nil
	}
	at, err := columnIndex(t, t.key)
	if err != nil {
		return err
	}
	var highest int64
	if err := tx.QueryRow(fmt.Sprintf("SELECT COALESCE(MAX(%s), 0) FROM %s", t.key, t.name)).
		Scan(&highest); err != nil {
		return fmt.Errorf("dataplane: reading the high-water mark of %s: %w", t.name, err)
	}

	fresh := make([][]interface{}, 0, len(incoming))
	for _, row := range incoming {
		key, ok := asInt64(row[at])
		if !ok || key <= highest {
			continue
		}
		fresh = append(fresh, row)
	}
	return insertRowsInto(tx, t, fresh)
}

// insertRowsInto loads rows that have already been filtered.
//
// Plain INSERT, not INSERT OR IGNORE: by the time a row reaches here the caller
// has decided it belongs, so a key collision is a fault in that decision and
// should surface as an error rather than be swallowed.
func insertRowsInto(tx *sql.Tx, t table, rows [][]interface{}) error {
	if len(rows) == 0 {
		return nil
	}

	cols := strings.Join(t.columns, ", ")
	placeholders := strings.TrimSuffix(strings.Repeat("?, ", len(t.columns)), ", ")
	stmt := fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)", t.name, cols, placeholders)

	prepared, err := tx.Prepare(stmt)
	if err != nil {
		return fmt.Errorf("dataplane: preparing insert into %s: %w", t.name, err)
	}
	defer prepared.Close()

	for _, row := range rows {
		if _, err := prepared.Exec(row...); err != nil {
			return fmt.Errorf("dataplane: inserting into %s: %w", t.name, err)
		}
	}
	return nil
}

func columnIndex(t table, column string) (int, error) {
	for i, c := range t.columns {
		if c == column {
			return i, nil
		}
	}
	return 0, fmt.Errorf("dataplane: %s is replicated without its %q column", t.name, column)
}

// isLocallyAuthored reports whether a scanned authored_locally value says the
// row belongs to this plane. The column is INTEGER, but a driver is free to
// hand back a string or a byte slice for it, and reading the wrong one of those
// as "not authored here" would delete a row that must survive.
func isLocallyAuthored(v interface{}) bool {
	n, ok := asInt64(v)
	return ok && n != 0
}

func asInt64(v interface{}) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case int:
		return int64(x), true
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case []byte:
		var n int64
		if _, err := fmt.Sscan(string(x), &n); err == nil {
			return n, true
		}
	case string:
		var n int64
		if _, err := fmt.Sscan(x, &n); err == nil {
			return n, true
		}
	}
	return 0, false
}

// keepColumn reports which column the protected-scope set constrains for a
// table, or "" when the table's rows are not owned by a scope.
//
// The protected set holds scope ids. Applying it to a table keyed by the row's
// own id would delete every row whose id is not a scope id -- which is every
// row -- so a retained scope would survive while its reservations and options
// were wiped, leaving the addresses it reserves allocatable by DHCP while the
// client holding one is offline. Each table is therefore constrained by the
// column that actually references a scope.
func keepColumn(t table) string {
	switch t.name {
	case "dhcp_scopes":
		return "id"
	case "dhcp_reservations", "dhcp_options", "dhcp_reservation_identity":
		return "scope_id"
	}
	return ""
}

func deleteTable(tx *sql.Tx, t table, keep map[string]bool) error {
	col := keepColumn(t)
	if len(keep) == 0 || col == "" {
		if _, err := tx.Exec("DELETE FROM " + t.name); err != nil {
			return fmt.Errorf("dataplane: clearing %s: %w", t.name, err)
		}
		return nil
	}

	// Keep the protected rows in place rather than deleting and re-inserting
	// them: a delete followed by an insert is two chances to lose the row.
	args := make([]interface{}, 0, len(keep))
	holders := make([]string, 0, len(keep))
	for id := range keep {
		args = append(args, id)
		holders = append(holders, "?")
	}
	query := fmt.Sprintf("DELETE FROM %s WHERE %s NOT IN (%s)",
		t.name, col, strings.Join(holders, ", "))
	if _, err := tx.Exec(query, args...); err != nil {
		return fmt.Errorf("dataplane: clearing %s: %w", t.name, err)
	}
	return nil
}

// dropOrphanLeases removes leases whose scope no longer exists.
//
// The control database used to do this with ON DELETE CASCADE. Leases live here
// now, so the equivalent has to be written out, and writing it out has the
// advantage that it can be counted and reported instead of happening silently.
func dropOrphanLeases(tx *sql.Tx) (int, error) {
	res, err := tx.Exec(`
		DELETE FROM dhcp_leases
		WHERE scope_id <> '' AND scope_id NOT IN (SELECT id FROM dhcp_scopes)`)
	if err != nil {
		return 0, fmt.Errorf("dataplane: dropping leases of removed scopes: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(n), nil
}

// reapplyLocalSerials restores the zone serials this store has bumped and not
// yet pushed, after the sync has replaced the zone rows.
//
// The guard mirrors the one on the far side: this only ever raises a serial, so
// a replace that happens to be ahead is left alone. Both ends of the serial
// therefore move in one direction only, which is the property a secondary's
// serial comparison depends on.
func reapplyLocalSerials(tx *sql.Tx) error {
	_, err := tx.Exec(`
		UPDATE dns_zones
		SET serial = (
			SELECT s.serial FROM dns_zone_serial_dirty s WHERE s.zone_id = dns_zones.id
		)
		WHERE id IN (SELECT zone_id FROM dns_zone_serial_dirty)
		  AND serial < (
			SELECT s.serial FROM dns_zone_serial_dirty s WHERE s.zone_id = dns_zones.id
		)`)
	if err != nil {
		return fmt.Errorf("dataplane: restoring locally bumped zone serials: %w", err)
	}
	return nil
}

func (r *Replicator) recordError(d Domain, cause error) {
	if _, err := r.store.Exec(`
		INSERT INTO dataplane_sync_state (domain, source_revision, synced_at, last_error)
		VALUES (?, 0, NULL, ?)
		ON CONFLICT(domain) DO UPDATE SET last_error = excluded.last_error`,
		string(d), cause.Error()); err != nil {
		slog.Warn("dataplane: recording a sync failure failed", "domain", d, "error", err)
	}
}

// SyncState is the probe view of one domain's replication.
type SyncState struct {
	Domain         Domain
	SourceRevision int64
	SyncedAt       string
	LastError      string
	// Behind is true after a failure or until the current projection has synced.
	Behind bool
}

// State reports what the store knows about a domain's replication.
func (s *Store) State(d Domain) (SyncState, error) {
	out := SyncState{Domain: d}
	var syncedAt sql.NullString
	var version int
	err := s.QueryRow(
		`SELECT source_revision, synced_at, last_error, projection_version FROM dataplane_sync_state WHERE domain = ?`,
		string(d)).Scan(&out.SourceRevision, &syncedAt, &out.LastError, &version)
	if err == sql.ErrNoRows {
		out.Behind = true
		return out, nil
	}
	if err != nil {
		return out, fmt.Errorf("dataplane: reading %s sync state: %w", d, err)
	}
	out.SyncedAt = syncedAt.String
	out.Behind = out.LastError != "" || !syncedAt.Valid || version != d.projectionVersion()
	return out, nil
}

// HasReplica reports whether the store holds any configuration for a domain.
//
// This is what separates "the control plane is down and I am serving yesterday's
// configuration" from "the control plane is down and I have nothing". The first
// starts; the second must refuse to, because a DHCP server that starts with no
// scopes looks healthy while answering nothing.
func (s *Store) HasReplica(d Domain) (bool, error) {
	switch d {
	case DomainDHCP:
		return s.hasRows("dhcp_scopes")
	case DomainDNS:
		return s.hasRows("dns_zones")
	case DomainFacts:
		return s.hasRows("dhcp_ipam_observation_events")
	case DomainLeases:
		return s.hasRows("dhcp_leases")
	default:
		return false, fmt.Errorf("dataplane: unknown domain %q", d)
	}
}

// HasAnyReplica reports whether the store holds anything for any of the given
// domains.
//
// This is the question a process actually has to answer at startup: not "was
// this particular domain ever synced" but "do I have anything at all to serve".
// A DNS process whose zones are present must start while the control database
// is down even if it has no DHCP scopes, and asking per domain would refuse it
// for the empty one.
func (s *Store) HasAnyReplica(domains []Domain) (bool, error) {
	for _, d := range domains {
		has, err := s.HasReplica(d)
		if err != nil {
			return false, err
		}
		if has {
			return true, nil
		}
	}
	return false, nil
}

func (s *Store) hasRows(table string) (bool, error) {
	var n int
	if err := s.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil {
		return false, fmt.Errorf("dataplane: counting %s: %w", table, err)
	}
	return n > 0, nil
}

func sortStrings(v []string) {
	for i := 1; i < len(v); i++ {
		for j := i; j > 0 && v[j] < v[j-1]; j-- {
			v[j], v[j-1] = v[j-1], v[j]
		}
	}
}

// isUnavailable reports whether an error means "the other database is not
// reachable" as opposed to "the query was wrong".
func isUnavailable(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"unable to open database file",
		"no such table",
		"database is locked",
		"disk i/o error",
		"connection refused",
		"bad connection",
		"closed",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}
