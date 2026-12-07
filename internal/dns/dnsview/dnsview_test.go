package dnsview

import (
	"errors"
	"testing"
)

// R8-022: an unknown view must be refused, not silently replaced by a default.
// Falling back would answer a query the operator never configured, from a zone
// the client was never meant to see.
func TestAnUnknownViewIsRefused(t *testing.T) {
	r := New()
	if err := r.Add("internal", []string{"corp.example."}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Resolve("external"); !errors.Is(err, ErrUnknownView) {
		t.Fatalf("unknown view err = %v, want ErrUnknownView", err)
	}
}

// A query that names no view uses the default when one is configured, and is a
// refusal when none is. Guessing a default would make an unconfigured server
// answer from zones the operator never selected.
func TestAnUnnamedViewUsesTheDefaultOnlyWhenOneExists(t *testing.T) {
	r := New()
	if err := r.Add("internal", []string{"corp.example."}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Resolve(""); !errors.Is(err, ErrNoDefaultView) {
		t.Fatalf("no default err = %v, want ErrNoDefaultView", err)
	}
	r.SetDefault("internal")
	v, err := r.Resolve("")
	if err != nil || v.Name != "internal" {
		t.Fatalf("default resolve = %+v, %v", v, err)
	}
}

// A server that has never been told about views answers everything in the one
// implicit context, so introducing the concept does not break a deployment
// that never used it.
func TestAServerWithNoViewsSeesEverything(t *testing.T) {
	r := New()
	v, err := r.Resolve("")
	if err != nil {
		t.Fatalf("a view-less server refused a query: %v", err)
	}
	if !v.Sees("anything.example.") {
		t.Fatal("the implicit context hid a zone")
	}
}

// R11-015: a view sees only its own zones, so one view's data cannot pollute
// another's answer.
func TestAViewSeesOnlyItsOwnZones(t *testing.T) {
	r := New()
	if err := r.Add("internal", []string{"corp.example."}); err != nil {
		t.Fatal(err)
	}
	if err := r.Add("external", []string{"public.example."}); err != nil {
		t.Fatal(err)
	}
	internal, _ := r.Resolve("internal")
	external, _ := r.Resolve("external")

	if !internal.Sees("corp.example.") || internal.Sees("public.example.") {
		t.Fatal("the internal view's visibility is wrong")
	}
	if !external.Sees("public.example.") || external.Sees("corp.example.") {
		t.Fatal("the external view's visibility is wrong")
	}
	// A zone name is matched on its label boundary, so a lookalike does not
	// slip into a view.
	if internal.Sees("notcorp.example.") {
		t.Fatal("a lookalike zone leaked into the internal view")
	}
}

// R11-015: a view name is a selector, never an identity. Naming a view must
// not be how a caller proves anything, so resolving one is all it can do.
func TestAViewNameIsNotAnIdentity(t *testing.T) {
	r := New()
	if err := r.Add("internal", []string{"corp.example."}); err != nil {
		t.Fatal(err)
	}
	v, err := r.Resolve("internal")
	if err != nil {
		t.Fatal(err)
	}
	// The view exposes visibility and nothing else: there is no field a caller
	// could present as a credential.
	if v.Name != "internal" {
		t.Fatalf("view = %+v", v)
	}
	if len(v.Zones) != 1 {
		t.Fatalf("the view exposes %d zones, want its own set only", len(v.Zones))
	}
}

// T018/T106: two views holding the same name with different data must not share
// a cache entry, or the first view to ask decides what the second one sees.
func TestTwoViewsDoNotShareACacheKey(t *testing.T) {
	internal := CacheKey("internal", "www.example.", 1, "A")
	external := CacheKey("external", "www.example.", 1, "A")
	if internal == external {
		t.Fatal("two views produced the same cache key")
	}
	// The separator cannot appear in a name, so a crafted view name cannot
	// collide with a crafted query name.
	craftedView := CacheKey("a", "b/c", 1, "A")
	craftedName := CacheKey("a\x00b", "c", 1, "A")
	if craftedView == craftedName {
		t.Fatal("a view name collided with a query name")
	}
}

// An empty view keeps the historical key shape, so a deployment that never
// configured views keeps its existing cache.
func TestTheEmptyViewKeepsTheHistoricalKeyShape(t *testing.T) {
	if got := CacheKey("", "www.example.", 1, "A"); got != "\x00www.example./A" {
		t.Fatalf("empty-view key = %q", got)
	}
}

// An unnamed view cannot be selected, so registering one would create a set of
// zones nothing can reach.
func TestAnUnnamedViewIsRefused(t *testing.T) {
	r := New()
	if err := r.Add("   ", []string{"corp.example."}); err == nil {
		t.Fatal("an unnamed view was registered")
	}
}

func TestNamesAreListedDeterministically(t *testing.T) {
	r := New()
	for _, n := range []string{"zulu", "alpha", "mike"} {
		if err := r.Add(n, nil); err != nil {
			t.Fatal(err)
		}
	}
	got := r.Names()
	want := []string{"alpha", "mike", "zulu"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("names = %v, want %v", got, want)
		}
	}
}
