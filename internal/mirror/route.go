// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package mirror

import (
	"context"

	"github.com/model-delivery/registry/internal/registry"
)

// Which upstreams may be asked about one repository.
//
// Every operation that goes upstream takes the upstreams it may ask from
// route, and from nothing else: a mirror, a sync, a pull-through listing and
// a file fetch. A route has two lists, because what is asked of an upstream
// is trusted in two different ways:
//
//   - names: what decides what a name means. The branches and tags, what a
//     branch or tag points at, and the file listing of a revision. Whoever
//     answers these decides what the registry serves.
//   - files: the content of a file a recorded listing names. Any upstream on
//     this list may send it, because it is verified against the digest the
//     listing gave, whichever upstream sends it.

// route is which upstreams may be asked about one repository, in the order
// they are asked.
type route struct {
	key   string
	names []member
	files []member
}

// route is the route for the repository with key key, from what reg
// records about it. reg may be nil: every repository then counts as one the
// registry does not hold.
func (s *Upstreams) route(_ context.Context, _ *registry.Registry, key string) (route, error) {
	return route{key: key, names: s.members, files: s.members}, nil
}

// startAt is list in its order, beginning with the member at pos (from 1)
// and going on with the others; list as it is when pos names none of them.
func startAt(list []member, pos int) []member {
	at := -1
	for i, m := range list {
		if m.pos == pos {
			at = i
		}
	}
	if at <= 0 {
		return list
	}
	out := make([]member, 0, len(list))
	out = append(out, list[at])
	out = append(out, list[:at]...)
	return append(out, list[at+1:]...)
}
