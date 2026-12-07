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
	"errors"
	"fmt"
	"sort"
	"strings"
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
