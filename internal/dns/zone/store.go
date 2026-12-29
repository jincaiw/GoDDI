package zone

import (
	"database/sql"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jincaiw/GoDDI/internal/dns/dnsview"
	"github.com/miekg/dns"
)

// zoneLoadAfterDBForTest allows a test to interleave two reloads. No-op in
// production; see store_reload_order_test.go.
var zoneLoadAfterDBForTest = func() {}

// ZoneRecord represents a DNS record stored in the zone.
type ZoneRecord struct {
	ID       string `json:"id"`
	ZoneID   string `json:"zone_id"`
	Name     string `json:"name"`
	Type     string `json:"type"`
	TTL      int    `json:"ttl"`
	Value    string `json:"value"`
	Priority int    `json:"priority,omitempty"`
	Port     int    `json:"port,omitempty"`
	Weight   int    `json:"weight,omitempty"`
	Tag      string `json:"tag,omitempty"`
	Flag     int    `json:"flag,omitempty"`
	Enabled  bool   `json:"enabled"`
}

// zoneData holds the in-memory data for a single zone.
type zoneData struct {
	viewID  string
	views   *dnsview.Store
	zone    *Zone
	records map[string][]dns.RR // key: lowercase name -> records
	// Built before publishing the snapshot. Flat zones need neither map.
	emptyNames map[string]struct{}
	wildcards  map[string][]dns.RR // suffix after "*."
	soa        *dns.SOA
	ns         []*dns.NS
	// special is set for zones that do not participate in authoritative
	// lookups ("allowed" / "blocked"); empty for normal zones.
	special string
}

// Store is an in-memory zone store that loads zones and records from the database.
// It provides fast lookup by zone name and is thread-safe.
type Store struct {
	mu          sync.RWMutex
	zones       map[string]*zoneData // key: lowercase zone name with trailing dot
	db          *sql.DB
	debounce    *time.Timer // debounce timer for Reload
	expiryTimer *time.Timer // reloads the served snapshot when its next record expires
	nextExpiry  time.Time
	closed      bool
	loadWG      sync.WaitGroup
	// loadSeq identifies a reload attempt. A load that read the DB before a
	// newer one started must not publish its older view when it finishes last.
	loadSeq uint64
	// expired holds secondary zones whose SOA EXPIRE elapsed without a
	// successful refresh. RFC 1035 §6.3 requires such a zone to stop
	// answering authoritatively: continuing to serve the local copy would
	// hand out data the primary may already have superseded (for example an
	// address that has since been reassigned).
	expired map[string]time.Time // key: lowercase zone name; value: expire time
}

// DB returns the store's database handle for read-only callers that need to
// consult related tables (for example a view binding). Callers must not close
// it; the store owns the handle.
func (s *Store) DB() *sql.DB { return s.db }

// NewStore creates a new zone store and loads data from the database.
func NewStore(db *sql.DB) *Store {
	s := &Store{
		zones:   make(map[string]*zoneData),
		expired: make(map[string]time.Time),
		db:      db,
	}
	if db != nil {
		s.Load()
	}
	return s
}

// MarkZoneExpired withholds authoritative answers for a zone until a
// successful refresh clears the state. It is idempotent so a periodic sweep
// can call it on every pass without extending the recorded expire time.
func (s *Store) MarkZoneExpired(zoneName string) {
	if zoneName == "" {
		return
	}
	key := strings.ToLower(dns.Fqdn(zoneName))

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.expired == nil {
		s.expired = make(map[string]time.Time)
	}
	if _, already := s.expired[key]; already {
		return
	}
	s.expired[key] = time.Now()
	slog.Warn("zone_store: secondary zone expired; withholding authoritative answers", "zone", key)
}

// ClearZoneExpired returns a zone to service after a successful refresh.
func (s *Store) ClearZoneExpired(zoneName string) {
	if zoneName == "" {
		return
	}
	key := strings.ToLower(dns.Fqdn(zoneName))

	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.expired[key]; ok {
		delete(s.expired, key)
		slog.Info("zone_store: secondary zone refreshed; authoritative answers resumed", "zone", key)
	}
}

// IsZoneExpired reports whether the zone is currently withheld.
func (s *Store) IsZoneExpired(zoneName string) bool {
	if zoneName == "" {
		return false
	}
	key := strings.ToLower(dns.Fqdn(zoneName))

	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.expired[key]
	return ok
}

// ExpiredZones returns the lowercase names of all currently withheld zones.
func (s *Store) ExpiredZones() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, 0, len(s.expired))
	for name := range s.expired {
		out = append(out, name)
	}
	return out
}

// Load loads all zones and records from the database.
// If the database query fails, the previously loaded zones are kept so a
// transient DB error cannot wipe authoritative data and break resolution.
func (s *Store) Load() {
	if s.db == nil {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.loadWG.Add(1)
	s.loadSeq++
	seq := s.loadSeq
	s.mu.Unlock()
	defer s.loadWG.Done()

	// Load data outside the lock to avoid blocking readers.
	newZones, nextExpiry := s.loadFromDB()
	zoneLoadAfterDBForTest()

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	if seq != s.loadSeq {
		// A newer reload started while this one was reading. Its view is
		// newer than ours; publishing ours would roll the data plane back.
		s.mu.Unlock()
		slog.Info("zone_store: discarding out-of-order reload", "seq", seq, "current", s.loadSeq)
		return
	}
	if newZones == nil {
		// loadFromDB signals a query failure with nil: retain the existing
		// map and keep answering authoritatively from the stale data.
		count := len(s.zones)
		if !s.nextExpiry.IsZero() && !s.nextExpiry.After(time.Now()) {
			// Do not let a transient database failure turn an expiry-triggered
			// reload into a one-shot timer. Retry until the expired records can
			// be removed from the authoritative snapshot.
			if s.expiryTimer != nil {
				s.expiryTimer.Stop()
			}
			s.expiryTimer = time.AfterFunc(5*time.Second, s.Load)
		}
		s.mu.Unlock()
		slog.Warn("zone_store: reload failed, keeping previous zone data", "count", count)
		return
	}
	s.zones = newZones
	s.nextExpiry = nextExpiry
	if s.expiryTimer != nil {
		s.expiryTimer.Stop()
		s.expiryTimer = nil
	}
	if !nextExpiry.IsZero() {
		// SQLite's datetime('now') comparison has second precision. Add one
		// second so a reload at the boundary cannot rediscover the same row
		// and repeatedly schedule an immediate timer.
		delay := time.Until(nextExpiry.Add(time.Second))
		if delay < 0 {
			delay = 0
		}
		s.expiryTimer = time.AfterFunc(delay, s.Load)
	}
	s.mu.Unlock()

	slog.Info("zone_store: loaded zones", "count", len(newZones))
}

// Close stops scheduled reloads and waits for any in-flight database read to
// finish. The caller retains ownership of the database connection.
func (s *Store) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		s.loadWG.Wait()
		return
	}
	s.closed = true
	if s.debounce != nil {
		s.debounce.Stop()
		s.debounce = nil
	}
	if s.expiryTimer != nil {
		s.expiryTimer.Stop()
		s.expiryTimer = nil
	}
	s.mu.Unlock()
	s.loadWG.Wait()
}

// loadFromDB performs all database queries and builds the zone map.
func (s *Store) loadFromDB() (map[string]*zoneData, time.Time) {
	tx, err := s.db.Begin()
	if err != nil {
		slog.Error("zone_store: failed to begin read snapshot", "error", err)
		return nil, time.Time{}
	}
	defer tx.Rollback()

	// Load zones with full metadata.
	zoneRows, err := tx.Query(`
		SELECT id, name, type, enabled, dnssec_enabled, default_ttl,
			soa_mname, soa_rname, serial, refresh, retry, expire, minimum,
			transfer_policy, update_policy, acl, COALESCE(catalog, ''), created_at, updated_at, COALESCE(view_id,'')
		FROM dns_zones WHERE enabled = 1
	`)
	if err != nil {
		slog.Error("zone_store: failed to load zones", "error", err)
		return nil, time.Time{}
	}
	defer zoneRows.Close()

	zoneMap := make(map[string]*Zone) // id -> Zone
	bindings := make(map[string]string)
	for zoneRows.Next() {
		var z Zone
		var viewID string
		var transferPolicy, updatePolicy, aclJSON sql.NullString
		if err := zoneRows.Scan(
			&z.ID, &z.Name, &z.Type, &z.Enabled, &z.DNSSECEnabled, &z.DefaultTTL,
			&z.SOA_MName, &z.SOA_RName, &z.Serial, &z.Refresh, &z.Retry, &z.Expire, &z.Minimum,
			&transferPolicy, &updatePolicy, &aclJSON, &z.Catalog, &z.CreatedAt, &z.UpdatedAt, &viewID,
		); err != nil {
			slog.Error("zone_store: failed to scan zone", "error", err)
			return nil, time.Time{}
		}
		if err := validateRecordTTL(z.DefaultTTL); err != nil {
			slog.Error("zone_store: invalid zone default TTL", "zone", z.Name, "error", err)
			return nil, time.Time{}
		}
		if err := validateSOATimer("refresh", z.Refresh); err != nil {
			slog.Error("zone_store: invalid SOA metadata", "zone", z.Name, "error", err)
			return nil, time.Time{}
		}
		if err := validateSOATimer("retry", z.Retry); err != nil {
			slog.Error("zone_store: invalid SOA metadata", "zone", z.Name, "error", err)
			return nil, time.Time{}
		}
		if err := validateSOATimer("expire", z.Expire); err != nil {
			slog.Error("zone_store: invalid SOA metadata", "zone", z.Name, "error", err)
			return nil, time.Time{}
		}
		if err := validateRecordTTL(z.Minimum); err != nil {
			slog.Error("zone_store: invalid SOA minimum", "zone", z.Name, "error", err)
			return nil, time.Time{}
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
		if viewID != "" {
			bindings[z.ID] = viewID
		}
		zoneMap[z.ID] = &z
	}
	if err := zoneRows.Err(); err != nil {
		slog.Error("zone_store: failed to iterate zones", "error", err)
		return nil, time.Time{}
	}
	if err := zoneRows.Close(); err != nil {
		slog.Error("zone_store: failed to close zone rows", "error", err)
		return nil, time.Time{}
	}

	// Read the zone, view selector and records in one SQLite snapshot.
	// On a bad view table, bound zones will be refused, global zones still work.
	var views *dnsview.Store
	if len(bindings) != 0 {
		views = dnsview.NewStore()
		if err := views.Load(tx); err != nil {
			slog.Error("zone_store: refusing view-bound zones", "error", err)
			views = nil
		}
	}

	// Load records. Records whose expiry is in the past are skipped so an
	// aged-out record never answers queries even before the cleanup task runs.
	recordRows, err := tx.Query(`
		SELECT id, zone_id, name, type, ttl, value, priority, port, weight, tag, flag, enabled, expires_at
		FROM dns_records
		WHERE enabled = 1 AND (expires_at IS NULL OR expires_at > datetime('now'))
	`)
	if err != nil {
		slog.Error("zone_store: failed to load records", "error", err)
		return nil, time.Time{}
	}
	defer recordRows.Close()

	// Group records by zone.
	zoneRecords := make(map[string][]ZoneRecord) // zoneID -> records
	var nextExpiry time.Time
	for recordRows.Next() {
		var r ZoneRecord
		var priority, port, weight, flag sql.NullInt64
		var tag sql.NullString
		var expiresAt sql.NullTime
		if err := recordRows.Scan(
			&r.ID, &r.ZoneID, &r.Name, &r.Type, &r.TTL, &r.Value,
			&priority, &port, &weight, &tag, &flag, &r.Enabled, &expiresAt,
		); err != nil {
			slog.Error("zone_store: failed to scan record", "error", err)
			return nil, time.Time{}
		}
		if expiresAt.Valid && (nextExpiry.IsZero() || expiresAt.Time.Before(nextExpiry)) {
			nextExpiry = expiresAt.Time
		}
		if priority.Valid {
			r.Priority = int(priority.Int64)
		}
		if port.Valid {
			r.Port = int(port.Int64)
		}
		if weight.Valid {
			r.Weight = int(weight.Int64)
		}
		if tag.Valid {
			r.Tag = tag.String
		}
		if flag.Valid {
			r.Flag = int(flag.Int64)
		}
		zoneRecords[r.ZoneID] = append(zoneRecords[r.ZoneID], r)
	}
	if err := recordRows.Err(); err != nil {
		slog.Error("zone_store: failed to iterate records", "error", err)
		return nil, time.Time{}
	}
	if err := recordRows.Close(); err != nil {
		slog.Error("zone_store: failed to close record rows", "error", err)
		return nil, time.Time{}
	}

	// Build in-memory zone data.
	newZones := make(map[string]*zoneData)
	for zoneID, z := range zoneMap {
		zd := &zoneData{
			zone:   z,
			viewID: bindings[zoneID], views: views,
			records: make(map[string][]dns.RR),
		}

		// Special zone types do not participate in authoritative lookups;
		// they act as allow/block policy zones instead.
		if z.Type == string(ZoneTypeAllowed) || z.Type == string(ZoneTypeBlocked) {
			zd.special = z.Type
		}

		zoneName := dns.Fqdn(strings.ToLower(z.Name))

		// A zone created via the API stores its SOA fields as zone columns
		// (soa_mname, soa_rname, serial, ...) and does not necessarily have
		// an SOA row in dns_records. Synthesize the SOA from the zone
		// metadata so apex SOA queries and negative answers work; an explicit
		// SOA record row still takes precedence.
		if z.SOA_MName != "" && z.SOA_RName != "" {
			zd.soa = &dns.SOA{
				Hdr: dns.RR_Header{
					Name:   zoneName,
					Rrtype: dns.TypeSOA,
					Class:  dns.ClassINET,
					Ttl:    uint32(z.DefaultTTL),
				},
				Ns:      dns.Fqdn(z.SOA_MName),
				Mbox:    dns.Fqdn(z.SOA_RName),
				Serial:  uint32(z.Serial),
				Refresh: uint32(z.Refresh),
				Retry:   uint32(z.Retry),
				Expire:  uint32(z.Expire),
				Minttl:  uint32(z.Minimum),
			}
		}

		for _, r := range zoneRecords[zoneID] {
			rr := buildRR(r, zoneName)
			if rr == nil {
				slog.Error("zone_store: invalid record prevents atomic snapshot reload", "zone", zoneName, "name", r.Name, "type", r.Type)
				return nil, time.Time{}
			}
			name := dns.Fqdn(strings.ToLower(r.Name))
			zd.records[name] = append(zd.records[name], rr)

			// Track SOA and NS separately for zone-level queries.
			switch r.Type {
			case "SOA":
				if soa, ok := rr.(*dns.SOA); ok {
					zd.soa = soa
				}
			case "NS":
				if ns, ok := rr.(*dns.NS); ok {
					zd.ns = append(zd.ns, ns)
				}
			}
		}

		zd.indexNames(zoneName)
		newZones[zoneName] = zd
	}

	if err := tx.Commit(); err != nil {
		slog.Error("zone_store: failed to commit read snapshot", "error", err)
		return nil, time.Time{}
	}
	return newZones, nextExpiry
}

// Reload reloads all zone data from the database with a debounce mechanism.
// If multiple changes happen within 500ms, only one reload is performed.
func (s *Store) Reload() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	if s.debounce != nil {
		s.debounce.Stop()
	}
	s.debounce = time.AfterFunc(500*time.Millisecond, func() {
		s.Load()
	})
	s.mu.Unlock()
}

// ReloadNow reloads synchronously, cancelling any pending debounced reload.
//
// Callers that must be able to observe the change on their very next query use
// this instead of Reload, which only guarantees "eventually". The DHCP linkage
// is the motivating case: a record written straight into dns_records is
// invisible to queries until the in-memory store picks it up, so a debounced
// reload would mean a client's name is unresolvable for an unbounded time after
// its ACK.
//
// It is a full re-read of every zone, so batch the work and reload once rather
// than calling it per row.
func (s *Store) ReloadNow() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	if s.debounce != nil {
		s.debounce.Stop()
		s.debounce = nil
	}
	s.mu.Unlock()
	s.Load()
}

// Lookup looks up records in a zone by query name and type.
// Returns the matching zone name, answer records, and whether a match was found.
func (s *Store) Lookup(qname string, qtype uint16) (string, []dns.RR, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	qname = dns.Fqdn(strings.ToLower(qname))

	// Try exact zone match first, then parent zones.
	name := qname
	for {
		if zd, ok := s.zones[name]; ok && zd.special == "" {
			answers := zd.lookupInZone(name, qname, qtype)
			if answers != nil {
				return name, answers, true
			}
		}

		// Move up one label.
		idx := strings.IndexByte(name, '.')
		if idx < 0 || idx >= len(name)-1 {
			break
		}
		name = name[idx+1:]

		if name == "." {
			if zd, ok := s.zones["."]; ok {
				answers := zd.lookupInZone(name, qname, qtype)
				if answers != nil {
					return ".", answers, true
				}
			}
			break
		}
	}

	return "", nil, false
}

// Query pins the access decision and records to one immutable publication.
// A reload between checking a binding and reading the answer cannot switch
// the request to a different view or to a less specific parent zone.
type Query struct {
	Zone            string
	Denied, Expired bool
	name            string
	data            *zoneData
}

// ForQuery selects the most specific visible zone before recursion or cache.
func (s *Store) ForQuery(qname, clientIP string) Query {
	s.mu.RLock()
	defer s.mu.RUnlock()
	name := dns.Fqdn(strings.ToLower(qname))
	for candidate := name; ; {
		if zd := s.zones[candidate]; zd != nil {
			if !zd.zone.ACL.ACLAllows(ACLQuery, clientIP) || !zd.views.AllowsID(zd.viewID, clientIP) {
				return Query{Denied: true}
			}
			if zd.special == "" {
				_, expired := s.expired[candidate]
				return Query{Zone: candidate, Expired: expired, name: name, data: zd}
			}
		}
		i := strings.IndexByte(candidate, '.')
		if i < 0 || i == len(candidate)-1 {
			return Query{}
		}
		candidate = candidate[i+1:]
	}
}

func (q Query) Lookup(qtype uint16) []dns.RR {
	if q.data == nil {
		return nil
	}
	return q.data.lookupInZone(q.Zone, q.name, qtype)
}

func (q Query) Delegation() ([]dns.RR, []dns.RR, bool) {
	return q.data.delegation(q.Zone, q.name)
}

func (q Query) IsForwardingZone() bool {
	return q.data != nil && (q.data.zone.Type == string(ZoneTypeForward) || q.data.zone.Type == string(ZoneTypeStub))
}

func (q Query) NameExists() bool { return q.data.nameExists(q.Zone, q.name) }
func (q Query) SOA() dns.RR {
	if q.data == nil || q.data.soa == nil {
		return nil
	}
	return q.data.soa
}

// MatchingZone returns the most specific local zone that would be
// authoritative for qname (exact or parent match), or "" if none.
func (s *Store) MatchingZone(qname string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()

	name := dns.Fqdn(strings.ToLower(qname))
	for {
		if zd, ok := s.zones[name]; ok && zd.special == "" {
			return name
		}
		idx := strings.IndexByte(name, '.')
		if idx < 0 || idx >= len(name)-1 {
			return ""
		}
		name = name[idx+1:]
		if name == "." {
			if zd, ok := s.zones["."]; ok && zd.special == "" {
				return "."
			}
			return ""
		}
	}
}

// ACLAllows checks the zone-level ACL of the most specific zone matching
// qname for the given kind ("query"/"transfer"/"update") and client IP.
// Returns true when no zone or no ACL restricts the kind.
func (s *Store) ACLAllows(kind, qname, ip string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()

	name := dns.Fqdn(strings.ToLower(qname))
	for {
		if zd, ok := s.zones[name]; ok {
			return zd.zone.ACL.ACLAllows(kind, ip)
		}
		idx := strings.IndexByte(name, '.')
		if idx < 0 || idx >= len(name)-1 {
			return true
		}
		name = name[idx+1:]
		if name == "." {
			if zd, ok := s.zones["."]; ok {
				return zd.zone.ACL.ACLAllows(kind, ip)
			}
			return true
		}
	}
}

// MatchSpecial returns "allowed" or "blocked" when qname falls inside the
// most specific special policy zone of that kind, "" otherwise.
func (s *Store) MatchSpecial(qname string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()

	name := dns.Fqdn(strings.ToLower(qname))
	for {
		if zd, ok := s.zones[name]; ok && zd.special != "" {
			return zd.special
		}
		idx := strings.IndexByte(name, '.')
		if idx < 0 || idx >= len(name)-1 {
			return ""
		}
		name = name[idx+1:]
		if name == "." {
			if zd, ok := s.zones["."]; ok && zd.special != "" {
				return zd.special
			}
			return ""
		}
	}
}

// IsForwardingZone reports whether qname belongs to the most specific
// forward or stub zone. Such zones defer record misses to the forwarding path
// rather than producing an authoritative negative response.
func (s *Store) IsForwardingZone(qname string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()

	name := dns.Fqdn(strings.ToLower(qname))
	for {
		if zd, ok := s.zones[name]; ok && zd.special == "" {
			return zd.zone.Type == string(ZoneTypeForward) || zd.zone.Type == string(ZoneTypeStub)
		}
		idx := strings.IndexByte(name, '.')
		if idx < 0 || idx >= len(name)-1 {
			return false
		}
		name = name[idx+1:]
		if name == "." {
			if zd, ok := s.zones["."]; ok && zd.special == "" {
				return zd.zone.Type == string(ZoneTypeForward) || zd.zone.Type == string(ZoneTypeStub)
			}
			return false
		}
	}
}

// ForwardTargets returns the upstream addresses configured for the most
// specific forward/stub zone matching qname, plus its kind. Forward zones
// take their upstreams from the ACL Notify list (reused as target list);
// stub zones resolve their NS records' nameservers from the loaded zone.
func (s *Store) ForwardTargets(qname string) (kind string, targets []string, ok bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	name := dns.Fqdn(strings.ToLower(qname))
	for {
		if zd, ok2 := s.zones[name]; ok2 {
			switch zd.zone.Type {
			case string(ZoneTypeForward):
				if len(zd.zone.ACL.GetNotify()) > 0 {
					return "forward", zd.zone.ACL.GetNotify(), true
				}
			case string(ZoneTypeStub):
				var addrs []string
				for _, ns := range zd.ns {
					host := ns.Ns
					addrs = append(addrs, net.JoinHostPort(strings.TrimSuffix(host, "."), "53"))
				}
				if len(addrs) > 0 {
					return "stub", addrs, true
				}
			}
		}
		idx := strings.IndexByte(name, '.')
		if idx < 0 || idx >= len(name)-1 {
			return "", nil, false
		}
		name = name[idx+1:]
		if name == "." {
			return "", nil, false
		}
	}
}

// ZoneSOA returns the SOA record of the given zone (used in the authority
// section of authoritative negative responses).
func (s *Store) ZoneSOA(zoneName string) dns.RR {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if zd, ok := s.zones[zoneName]; ok && zd.soa != nil {
		return zd.soa
	}
	return nil
}

// NameExists reports whether any record with the exact qname exists in the
// zone (any type). Used to distinguish NODATA from NXDOMAIN.
func (s *Store) NameExists(zoneName, qname string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.zones[zoneName].nameExists(zoneName, qname)
}

func (zd *zoneData) nameExists(zoneName, qname string) bool {
	if zd == nil {
		return false
	}
	fqdn := dns.Fqdn(strings.ToLower(qname))
	if _, exists := zd.records[fqdn]; exists {
		return true
	}
	// Wildcards and empty non-terminals yield NODATA, not NXDOMAIN.
	if fqdn == zoneName || zd.wildcard(zoneName, fqdn) != nil {
		return true
	}
	_, exists := zd.emptyNames[fqdn]
	return exists
}

// Delegation returns the referral for a name delegated out of a zone: the NS
// RRset at the closest enclosing delegation point, plus the glue the zone holds
// for those name servers.
//
// R6-001: a name below a child NS is not this zone's to answer. Returning the
// local NXDOMAIN for it would tell a resolver the child zone does not exist,
// and the resolver would then stop walking and never reach the real servers.
//
// The delegation point is the longest ancestor of qname that owns an NS RRset
// and is not the zone apex: the apex NS describes this zone, not a child.
func (s *Store) Delegation(zoneName, qname string) (ns []dns.RR, glue []dns.RR, ok bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.zones[zoneName].delegation(zoneName, qname)
}

func (zd *zoneData) delegation(zoneName, qname string) (ns []dns.RR, glue []dns.RR, ok bool) {
	if zd == nil {
		return nil, nil, false
	}
	zone := dns.Fqdn(strings.ToLower(zoneName))
	qname = dns.Fqdn(strings.ToLower(qname))
	if !dns.IsSubDomain(zone, qname) || qname == zone {
		return nil, nil, false
	}

	labels := dns.SplitDomainName(qname)
	for i := 0; i < len(labels); i++ {
		candidate := dns.Fqdn(strings.Join(labels[i:], "."))
		if candidate == zone || !dns.IsSubDomain(zone, candidate) {
			break
		}
		rrs, exists := zd.records[candidate]
		if !exists {
			continue
		}
		var nsSet []dns.RR
		var targets []string
		for _, rr := range rrs {
			if n, isNS := rr.(*dns.NS); isNS {
				nsSet = append(nsSet, n)
				targets = append(targets, dns.Fqdn(strings.ToLower(n.Ns)))
			}
		}
		if len(nsSet) == 0 {
			continue
		}
		// Glue: address records this zone holds for the name servers, so a
		// resolver can reach the child without a chicken-and-egg lookup.
		var glueSet []dns.RR
		for _, target := range targets {
			for _, rr := range zd.records[target] {
				switch rr.(type) {
				case *dns.A, *dns.AAAA:
					glueSet = append(glueSet, rr)
				}
			}
		}
		return nsSet, glueSet, true
	}
	return nil, nil, false
}

// indexNames moves the descendant scan out of the query path. Use DNS
// label boundaries so an escaped dot does not introduce a false ancestor.
func (zd *zoneData) indexNames(apex string) {
	for name, rr := range zd.records {
		if strings.HasPrefix(name, "*.") {
			if zd.wildcards == nil {
				zd.wildcards = make(map[string][]dns.RR)
			}
			zd.wildcards[name[2:]] = rr
		}
		for offset := 0; ; {
			next, end := dns.NextLabel(name, offset)
			if end || len(name)-next <= len(apex) {
				break
			}
			parent := name[next:]
			if !dns.IsSubDomain(apex, parent) {
				break
			}
			if _, indexed := zd.emptyNames[parent]; indexed {
				break
			}
			if _, owns := zd.records[parent]; owns {
				break
			}
			if zd.emptyNames == nil {
				zd.emptyNames = make(map[string]struct{})
			}
			zd.emptyNames[parent] = struct{}{}
			offset = next
		}
	}
}

// Look up the nearest wildcard first, stopping at the zone boundary.
func (zd *zoneData) wildcard(apex, name string) []dns.RR {
	if len(zd.wildcards) == 0 || !dns.IsSubDomain(apex, name) {
		return nil
	}
	for offset := 0; ; {
		next, end := dns.NextLabel(name, offset)
		if end || len(name)-next < len(apex) {
			return nil
		}
		if rr := zd.wildcards[name[next:]]; rr != nil {
			return rr
		}
		offset = next
	}
}

// lookupInZone searches for matching records in a specific zone.
func (zd *zoneData) lookupInZone(zoneName, qname string, qtype uint16) []dns.RR {

	// SOA query for the zone itself.
	if qtype == dns.TypeSOA && strings.EqualFold(qname, zoneName) {
		if zd.soa != nil {
			return []dns.RR{zd.soa}
		}
		return nil
	}

	// NS query for the zone itself.
	if qtype == dns.TypeNS && strings.EqualFold(qname, zoneName) {
		if len(zd.ns) > 0 {
			result := make([]dns.RR, len(zd.ns))
			for i, ns := range zd.ns {
				result[i] = ns
			}
			return result
		}
		return nil
	}

	// Look up records by name.
	rrs, ok := zd.records[qname]
	if !ok {
		wild := zd.wildcard(zoneName, qname)
		if wild == nil {
			return nil
		}
		rrs = rewriteRRName(wild, qname)
	}

	// Filter by type.
	var answers []dns.RR
	for _, rr := range rrs {
		if rr.Header().Rrtype == qtype {
			answers = append(answers, rr)
		}
	}

	// If no specific type match, check for CNAME (unless querying for CNAME).
	if len(answers) == 0 && qtype != dns.TypeCNAME {
		for _, rr := range rrs {
			if rr.Header().Rrtype == dns.TypeCNAME {
				answers = append(answers, rr)
			}
		}
	}

	return answers
}

// rewriteRRName returns copies of rrs with their owner name set to name, so a
// wildcard answer is presented under the name that was actually queried.
func rewriteRRName(rrs []dns.RR, name string) []dns.RR {
	out := make([]dns.RR, 0, len(rrs))
	for _, rr := range rrs {
		clone := dns.Copy(rr)
		clone.Header().Name = name
		out = append(out, clone)
	}
	return out
}

// GetZoneSOA returns the SOA record for a zone.
func (s *Store) GetZoneSOA(zoneName string) *dns.SOA {
	s.mu.RLock()
	defer s.mu.RUnlock()

	zd, ok := s.zones[dns.Fqdn(strings.ToLower(zoneName))]
	if !ok {
		return nil
	}
	return zd.soa
}

// ZoneNames returns all loaded zone names.
func (s *Store) ZoneNames() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()

	names := make([]string, 0, len(s.zones))
	for name := range s.zones {
		names = append(names, name)
	}
	return names
}

// GetDB returns the underlying database connection.
func (s *Store) GetDB() *sql.DB {
	return s.db
}

// buildRR constructs a dns.RR from a ZoneRecord.
func buildRR(r ZoneRecord, zoneName string) dns.RR {
	if r.TTL < 0 || uint64(r.TTL) > 2147483647 {
		return nil
	}
	ttl := uint32(r.TTL)

	name := r.Name
	if name == "" || name == "@" {
		name = zoneName
	}
	name = dns.Fqdn(name)

	qtype, ok := dns.StringToType[r.Type]
	if !ok {
		return nil
	}
	hdr := dns.RR_Header{
		Name:   name,
		Rrtype: qtype,
		Class:  dns.ClassINET,
		Ttl:    ttl,
	}

	switch r.Type {
	case "A":
		ip := net.ParseIP(r.Value)
		if ip == nil {
			return nil
		}
		return &dns.A{Hdr: hdr, A: ip}

	case "AAAA":
		ip := net.ParseIP(r.Value)
		if ip == nil {
			return nil
		}
		return &dns.AAAA{Hdr: hdr, AAAA: ip}

	case "CNAME":
		return &dns.CNAME{Hdr: hdr, Target: dns.Fqdn(r.Value)}

	case "DNAME":
		return &dns.DNAME{Hdr: hdr, Target: dns.Fqdn(r.Value)}

	case "MX":
		return &dns.MX{Hdr: hdr, Preference: uint16(r.Priority), Mx: dns.Fqdn(r.Value)}

	case "TXT":
		return &dns.TXT{Hdr: hdr, Txt: splitTXT(r.Value)}

	case "SRV":
		return &dns.SRV{
			Hdr:      hdr,
			Priority: uint16(r.Priority),
			Weight:   uint16(r.Weight),
			Port:     uint16(r.Port),
			Target:   dns.Fqdn(r.Value),
		}

	case "PTR":
		return &dns.PTR{Hdr: hdr, Ptr: dns.Fqdn(r.Value)}

	case "NS":
		return &dns.NS{Hdr: hdr, Ns: dns.Fqdn(r.Value)}

	case "SOA":
		parts := strings.Fields(r.Value)
		if len(parts) < 7 {
			return nil
		}
		serial := mustUint32(parts[2])
		refresh := mustUint32(parts[3])
		retry := mustUint32(parts[4])
		expire := mustUint32(parts[5])
		minttl := mustUint32(parts[6])
		return &dns.SOA{
			Hdr:     hdr,
			Ns:      dns.Fqdn(parts[0]),
			Mbox:    dns.Fqdn(parts[1]),
			Serial:  serial,
			Refresh: refresh,
			Retry:   retry,
			Expire:  expire,
			Minttl:  minttl,
		}

	case "CAA":
		return &dns.CAA{
			Hdr:   hdr,
			Flag:  uint8(r.Flag),
			Tag:   r.Tag,
			Value: r.Value,
		}

	case "NAPTR":
		// Value holds the complete NAPTR RDATA after order and preference.
		// Parsing presentation form preserves its quoted character strings and
		// replacement name without adding schema columns for the RDATA fields.
		rr, err := dns.NewRR(name + " " + strconv.FormatUint(uint64(ttl), 10) + " IN NAPTR " +
			strconv.Itoa(r.Priority) + " " + strconv.Itoa(r.Weight) + " " + normalizeNAPTRValue(r.Value))
		if err != nil {
			return nil
		}
		naptr, ok := rr.(*dns.NAPTR)
		if !ok {
			return nil
		}
		naptr.Hdr = hdr
		return naptr

	case "SSHFP":
		parts := strings.Fields(r.Value)
		if len(parts) < 3 {
			return nil
		}
		return &dns.SSHFP{
			Hdr:         hdr,
			Algorithm:   uint8(mustUint32(parts[0])),
			Type:        uint8(mustUint32(parts[1])),
			FingerPrint: parts[2],
		}

	case "TLSA":
		parts := strings.Fields(r.Value)
		if len(parts) < 4 {
			return nil
		}
		return &dns.TLSA{
			Hdr:          hdr,
			Usage:        uint8(mustUint32(parts[0])),
			Selector:     uint8(mustUint32(parts[1])),
			MatchingType: uint8(mustUint32(parts[2])),
			Certificate:  parts[3],
		}

	case "DS":
		parts := strings.Fields(r.Value)
		if len(parts) < 4 {
			return nil
		}
		return &dns.DS{
			Hdr:        hdr,
			KeyTag:     uint16(mustUint32(parts[0])),
			Algorithm:  uint8(mustUint32(parts[1])),
			DigestType: uint8(mustUint32(parts[2])),
			Digest:     parts[3],
		}

	case "DNSKEY":
		parts := strings.Fields(r.Value)
		if len(parts) < 4 {
			return nil
		}
		return &dns.DNSKEY{
			Hdr:       hdr,
			Flags:     uint16(mustUint32(parts[0])),
			Protocol:  uint8(mustUint32(parts[1])),
			Algorithm: uint8(mustUint32(parts[2])),
			PublicKey: parts[3],
		}

	case "URI":
		return &dns.URI{
			Hdr:      hdr,
			Priority: uint16(r.Priority),
			Weight:   uint16(r.Weight),
			Target:   r.Value,
		}

	case "RP":
		parts := strings.Fields(r.Value)
		if len(parts) < 2 {
			return nil
		}
		return &dns.RP{
			Hdr:  hdr,
			Mbox: dns.Fqdn(parts[0]),
			Txt:  dns.Fqdn(parts[1]),
		}

	case "SVCB", "HTTPS":
		// RFC 9460 presentation format: "priority target [key=value ...]".
		// Delegate to miekg's parser so SvcParams are handled correctly.
		rr, err := dns.NewRR(name + " " + strconv.FormatUint(uint64(ttl), 10) + " IN " + r.Type + " " + r.Value)
		if err != nil {
			return nil
		}
		return rr

	default:
		// Generic fallback (RFC 3597): parse the record from presentation
		// format so less common types (HINFO, LOC, SPF, unknown types
		// stored as \# ...) still answer authoritatively. Technitium
		// supports unknown record types the same way.
		rr, err := dns.NewRR(name + " " + strconv.FormatUint(uint64(ttl), 10) + " IN " + r.Type + " " + r.Value)
		if err != nil {
			return nil
		}
		return rr
	}
}

// splitTXT splits a TXT record value into 255-byte chunks.
func splitTXT(s string) []string {
	if len(s) <= 255 {
		return []string{s}
	}
	var chunks []string
	for len(s) > 255 {
		chunks = append(chunks, s[:255])
		s = s[255:]
	}
	if len(s) > 0 {
		chunks = append(chunks, s)
	}
	return chunks
}

// TXTStringsRepresentable reports whether the current dns_records value
// column can reconstruct the supplied TXT character-string boundaries.
func TXTStringsRepresentable(parts []string) bool {
	if len(parts) == 0 {
		return false
	}
	rebuilt := splitTXT(strings.Join(parts, ""))
	if len(parts) != len(rebuilt) {
		return false
	}
	for i := range parts {
		if parts[i] != rebuilt[i] {
			return false
		}
	}
	return true
}

// mustUint32 parses a string as uint32, returning 0 on error.
func mustUint32(s string) uint32 {
	v, err := strconv.ParseUint(s, 10, 32)
	if err != nil {
		return 0
	}
	return uint32(v)
}
