// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package mirror

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

// scoped is a list of upstreams with the given scopes, in order; a nil
// scope is an upstream with none.
func scoped(t *testing.T, scopes ...[]string) *Upstreams {
	t.Helper()
	list := make([]*Upstream, len(scopes))
	for i, scope := range scopes {
		list[i] = &Upstream{Endpoint: "https://" + string(rune('a'+i)) + ".example", Scope: scope}
	}
	set, err := NewUpstreams(list, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return set
}

// Which upstreams are asked about a repository: those whose scope matches
// it when any does, and otherwise those with no scope.
func TestEligibleUpstreams(t *testing.T) {
	t.Parallel()
	set := scoped(t, nil, []string{"acme/*", "datasets/acme/*"}, []string{"acme/*"}, nil, []string{"*/*-GGUF"})
	tests := []struct {
		key  string
		want []int
	}{
		{"acme/tiny", []int{2, 3}},               // two claim the same pattern: both, in order
		{"datasets/acme/table", []int{2}},        // a dataset pattern names datasets only
		{"other/tiny", []int{1, 4}},              // no scope claims it: the unscoped ones
		{"datasets/other/table", []int{1, 4}},    // nor this one
		{"other/tiny-GGUF", []int{5}},            // a pattern over the name
		{"acme/tiny-GGUF", []int{2, 3, 5}},       // claimed by three
		{"datasets/acme/tiny-GGUF", []int{2}},    // * does not match a slash
		{"acmeco/tiny", []int{1, 4}},             // a namespace is matched whole
		{"Acme/tiny", []int{1, 4}},               // and ids are case-sensitive
		{"datasets/acme/sub/table", []int{1, 4}}, // a key that is not valid matches no pattern
	}
	for _, tc := range tests {
		if got := positions(set.eligible(tc.key)); !slices.Equal(got, tc.want) {
			t.Errorf("%s: asked of %v, want %v", tc.key, got, tc.want)
		}
	}
	// With no scope at all, every upstream, as before.
	if got := positions(scoped(t, nil, nil).eligible("acme/tiny")); !slices.Equal(got, []int{1, 2}) {
		t.Errorf("unscoped: %v", got)
	}
	// Every upstream scoped, and none matching: nobody is asked.
	if got := scoped(t, []string{"acme/*"}).eligible("other/tiny"); len(got) != 0 {
		t.Errorf("a key no scope covers is asked of %v", positions(got))
	}
}

// A scope pattern must be a glob that can match a repository key.
func TestScopePatterns(t *testing.T) {
	t.Parallel()
	tests := []struct {
		pattern string
		ok      bool
	}{
		{"acme/*", true},
		{"*/*", true},
		{"*/*-GGUF", true},
		{"datasets/acme/*", true},
		{"datasets/*/*", true},
		{"*/acme/*", true}, // its first part can be "datasets"
		{"acme/[", false},  // not a glob
		{"acme", false},    // one part: matches no key
		{"*", false},
		{"acme/team/*", false}, // three parts, the first not "datasets"
		{"datasets/acme/team/*", false},
		{"models/acme/*", false},
	}
	for _, tc := range tests {
		err := CheckScopePattern(tc.pattern)
		if (err == nil) != tc.ok {
			t.Errorf("%q: %v, want ok %v", tc.pattern, err, tc.ok)
		}
	}
	// The allow list keeps accepting any glob, as it always has.
	if err := CheckPattern("acme"); err != nil {
		t.Errorf("CheckPattern refuses a glob: %v", err)
	}
	if _, err := NewUpstreams([]*Upstream{{Endpoint: "https://a.example", Scope: []string{"acme"}}}, nil, nil); err == nil ||
		!strings.Contains(err.Error(), "upstream 1") {
		t.Errorf("a list with a scope that matches nothing: %v", err)
	}
}

// The route of a repository under scopes: a held repository bound to an
// upstream whose scope does not match it has no upstream for its names until
// it is moved, and its files come from the upstreams it is in scope of.
func TestRouteUnderScopes(t *testing.T) {
	t.Parallel()
	set := scoped(t, nil, []string{"acme/*"})
	if rt := set.routeOf("acme/tiny", true, "https://b.example"); !slices.Equal(positions(rt.names), []int{2}) {
		t.Errorf("bound in scope: names from %v", positions(rt.names))
	}
	rt := set.routeOf("other/tiny", true, "https://b.example")
	if len(rt.names) != 0 || !slices.Equal(positions(rt.files), []int{1}) {
		t.Fatalf("bound out of scope: names %v, files %v", positions(rt.names), positions(rt.files))
	}
	var owner *OwnerError
	if err := set.unasked(rt); !errors.As(err, &owner) || owner.Position != 2 || !FromUpstream(err) || !strings.Contains(err.Error(), "--rebind") {
		t.Fatalf("out of scope: %v", err)
	}
	if pos, state := set.Binding("other/tiny", "https://b.example"); pos != 2 || state != BindingOutOfScope {
		t.Errorf("binding %d %q", pos, state)
	}
	// A rebinding mirror asks the upstreams it is in scope of.
	if rt := set.Rebinding().routeOf("other/tiny", true, "https://b.example"); !slices.Equal(positions(rt.names), []int{1}) {
		t.Errorf("rebinding: names from %v", positions(rt.names))
	}
	// A name no scope covers, with every upstream scoped, is not found.
	only := scoped(t, []string{"acme/*"})
	if err := only.unasked(only.routeOf("other/tiny", false, "")); !errors.Is(err, ErrUpstreamNotFound) {
		t.Errorf("no upstream in scope: %v", err)
	}
}
