// Package dnsview selects which zones a query can see.
//
// A view is a resolution context, not an identity. It answers "which zones are
// visible to this query", and it must never answer "who is asking" -- an
// operator who treats a view name as a credential has built an authorization
// system out of a lookup selector, and a client that can name a view can then
// name any view.
//
// Two properties follow, and they are what R8-022, R11-015, T018 and T106 are
// about:
//
//   - An unknown view is refused, not silently replaced by a default. Falling
//     back would answer a query the operator never configured, and the answer
//     would come from a zone the client was never meant to see.
//   - The cache key carries the view. Two views that hold the same name with
//     different data must not share an entry, or the first view to ask decides
//     what the second one sees.
package dnsview

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"sort"
	"strings"
	"sync"
)

// ErrUnknownView means the query named a view this server does not serve.
var ErrUnknownView = errors.New("unknown DNS view")

// ErrNoDefaultView means a query named no view and none is configured, so
// there is no context to answer in.
var ErrNoDefaultView = errors.New("no default DNS view is configured")

// View is a named set of zones.
type View struct {
	Name  string
	Zones map[string]bool
}

// Registry holds the configured views.
type Registry struct {
	views       map[string]*View
	defaultView string
}

// New returns an empty registry. With no views configured every query is
// answered in the implicit default context, which is what a server that has
// never heard of views does.
func New() *Registry {
	return &Registry{views: map[string]*View{}}
}

// Add registers a view. An empty name is refused: an unnamed view cannot be
// selected, so it would be a set of zones nothing can reach.
func (r *Registry) Add(name string, zones []string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("a view needs a name")
	}
	v := &View{Name: name, Zones: map[string]bool{}}
	for _, z := range zones {
		v.Zones[normalize(z)] = true
	}
	r.views[name] = v
	return nil
}

// SetDefault names the view a query with no view uses. An empty name clears
// it, which makes every such query a refusal rather than a guess.
func (r *Registry) SetDefault(name string) {
	r.defaultView = strings.TrimSpace(name)
}

// Default reports the configured default view name.
func (r *Registry) Default() string { return r.defaultView }

// Names lists the configured views, sorted so a caller can render them
// deterministically.
func (r *Registry) Names() []string {
	out := make([]string, 0, len(r.views))
	for n := range r.views {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// Resolve decides which view a query is answered in.
//
// An empty requested name uses the default when one is configured and is a
// refusal otherwise. A name that is not configured is always a refusal: a
// silent fallback would answer from zones the client was never meant to see,
// and the operator would have no way to tell the difference from a working
// lookup.
func (r *Registry) Resolve(requested string) (*View, error) {
	requested = strings.TrimSpace(requested)
	if requested == "" {
		if r.defaultView == "" {
			if len(r.views) == 0 {
				// No views at all: the server has never been told about them,
				// so every zone is visible in the one implicit context.
				return &View{Name: "", Zones: nil}, nil
			}
			return nil, ErrNoDefaultView
		}
		requested = r.defaultView
	}
	v, ok := r.views[requested]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownView, requested)
	}
	return v, nil
}

// Sees reports whether a view can see a zone. A view with no zone list sees
// everything, which is the implicit single-context server.
func (v *View) Sees(zoneName string) bool {
	if v == nil || v.Zones == nil {
		return true
	}
	return v.Zones[normalize(zoneName)]
}

// CacheKey is the key a response is cached under. It carries the view, so two
// views holding the same name with different data never share an entry.
func CacheKey(view, qname string, qtype uint16, typeName string) string {
	if typeName == "" {
		typeName = fmt.Sprintf("TYPE%d", qtype)
	}
	return view + "\x00" + strings.ToLower(qname) + "/" + typeName
}

func normalize(s string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(s)), ".")
}

// StoredView is one view loaded from the control-plane store.
type StoredView struct {
	ID          string
	Name        string
	SourceCIDRs []string
	prefixes    []netip.Prefix
	Priority    int
	Revision    int64
}

// Store loads views from the database and selects the one that claims a
// client. It is safe for concurrent reads after Load.
type Store struct {
	mu    sync.RWMutex
	views []StoredView
}

// NewStore returns an empty store. Only unbound zones are global.
func NewStore() *Store { return &Store{} }

// Load replaces the loaded views from a database. An error leaves the previous
// set in place, so a failed reload cannot silently drop visibility rules.
func (s *Store) Load(db interface {
	Query(string, ...any) (*sql.Rows, error)
}) error {
	rows, err := db.Query(`
		SELECT id, name, source_cidrs, priority, revision
		FROM dns_views ORDER BY priority DESC, name`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var loaded []StoredView
	for rows.Next() {
		var v StoredView
		var raw string
		if err := rows.Scan(&v.ID, &v.Name, &raw, &v.Priority, &v.Revision); err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(raw), &v.SourceCIDRs); err != nil {
			return fmt.Errorf("view %s has invalid source CIDRs: %w", v.Name, err)
		}
		// Compile once at snapshot load, not once per DNS packet.
		for _, cidr := range v.SourceCIDRs {
			if p, err := netip.ParsePrefix(cidr); err == nil {
				v.prefixes = append(v.prefixes, p)
			}
		}
		loaded = append(loaded, v)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	s.views = loaded
	s.mu.Unlock()
	return nil
}

// Views returns the loaded views, newest priority first.
func (s *Store) Views() []StoredView {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]StoredView, len(s.views))
	for i, v := range s.views {
		out[i] = v
		out[i].SourceCIDRs = append([]string(nil), v.SourceCIDRs...)
	}
	return out
}

// Match selects the view for a client address. A view claims a client when the
// address falls in one of its source CIDRs. Among claiming views, the highest
// priority wins; ties are broken by the load order, which is name-sorted so
// the result is deterministic.
//
// A valid IP with an explicit prefix length in a stored CIDR is required: an
// unparseable entry is ignored rather than treated as matching everything.
func (s *Store) Match(clientIP string) *StoredView {
	v := s.match(clientIP)
	if v == nil {
		return nil
	}
	copied := *v
	copied.SourceCIDRs = append([]string(nil), v.SourceCIDRs...)
	return &copied
}

func (s *Store) match(clientIP string) *StoredView {
	ip, err := netip.ParseAddr(strings.TrimSpace(clientIP))
	if err != nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	ip = ip.Unmap()
	var best *StoredView
	bestBits := -1
	for i := range s.views {
		v := &s.views[i]
		for _, prefix := range v.prefixes {
			if !prefix.Contains(ip) {
				continue
			}
			if best == nil || v.Priority > best.Priority ||
				(v.Priority == best.Priority && prefix.Bits() > bestBits) {
				best, bestBits = v, prefix.Bits()
			}
		}
	}
	return best
}

// AllowsID checks a binding from the same snapshot as the view selectors.
// An unresolved binding cannot turn a restricted zone into a global zone.
func (s *Store) AllowsID(viewID, clientIP string) bool {
	if viewID == "" {
		return true
	}
	if s == nil {
		return false
	}
	v := s.match(clientIP)
	return v != nil && v.ID == viewID
}

// Allows is the management-side lookup. The packet path uses AllowsID with
// a binding already read alongside the in-memory zone records.
func (s *Store) Allows(db *sql.DB, clientIP, zoneName string) bool {
	var viewID sql.NullString
	err := db.QueryRow(`SELECT view_id FROM dns_zones WHERE name=?`, zoneName).Scan(&viewID)
	if errors.Is(err, sql.ErrNoRows) {
		// With no configured views an absent zone is outside our authority.
		s.mu.RLock()
		defer s.mu.RUnlock()
		return len(s.views) == 0
	}
	return err == nil && s.AllowsID(viewID.String, clientIP)
}
