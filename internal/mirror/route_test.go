// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package mirror

import (
	"slices"
	"testing"
)

// positions is the places in the list of members, in their order.
func positions(list []member) []int {
	out := make([]int, len(list))
	for i, m := range list {
		out[i] = m.pos
	}
	return out
}

// Which upstreams may be asked about a repository: its own alone for its
// names once it is held from one that is configured, every upstream in
// order otherwise, and every upstream for its files.
func TestRouteOfARepository(t *testing.T) {
	t.Parallel()
	set := upstreams(t, nil, []string{"https://a.example", "https://svc:pw@b.example", "https://c.example"}, nil)
	tests := []struct {
		name      string
		held      bool
		recorded  string
		names     []int
		position  int
		binding   BindingState
		mayNameAt int
	}{
		{name: "not held", names: []int{1, 2, 3}, mayNameAt: 3},
		{name: "created here", held: true, names: []int{1, 2, 3}, mayNameAt: 2},
		{name: "from the second", held: true, recorded: "https://svc:xxxxx@b.example", names: []int{2}, position: 2, binding: BindingBound, mayNameAt: 2},
		{name: "from the third", held: true, recorded: "https://c.example", names: []int{3}, position: 3, binding: BindingBound, mayNameAt: 3},
		{name: "from one no longer configured", held: true, recorded: "https://gone.example", names: []int{1, 2, 3}, binding: BindingUnconfigured, mayNameAt: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rt := set.routeOf("acme/tiny", tc.held, tc.recorded)
			if got := positions(rt.names); !slices.Equal(got, tc.names) {
				t.Errorf("names from %v, want %v", got, tc.names)
			}
			if got := positions(rt.files); !slices.Equal(got, []int{1, 2, 3}) {
				t.Errorf("files from %v, want every upstream", got)
			}
			if !rt.mayName(tc.mayNameAt) {
				t.Errorf("upstream %d may not answer for its names", tc.mayNameAt)
			}
			if tc.held {
				if pos, state := set.Binding("acme/tiny", tc.recorded); pos != tc.position || state != tc.binding {
					t.Errorf("binding %d %q, want %d %q", pos, state, tc.position, tc.binding)
				}
			}
		})
	}
	if bound := set.routeOf("acme/tiny", true, "https://a.example"); bound.mayName(2) {
		t.Error("another upstream may answer for a bound repository's names")
	}
	if got := positions(startAt(set.members, 2)); !slices.Equal(got, []int{2, 1, 3}) {
		t.Errorf("starting at the second: %v", got)
	}
}
