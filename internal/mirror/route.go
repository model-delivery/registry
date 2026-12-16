// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package mirror

import (
	"context"
	"errors"
	"fmt"

	"github.com/model-delivery/registry/internal/kit"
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
//     branch or tag points at, and the file listing of a revision, whether
//     it is asked for by a name or by its id. Whoever answers these decides
//     what the registry serves.
//   - files: the content of a file a recorded listing names. Any upstream on
//     this list may send it, because it is verified against the digest the
//     listing gave, whichever upstream sends it.
//
// A repository the registry recorded from an upstream is bound to that
// upstream: the one its upstream field names. Its names come from that
// upstream and no other. When the upstream cannot be reached, nothing about
// the repository's names changes: no other upstream is asked for them, so a
// hub that is listed beside the repository's own cannot answer for it,
// whether it is listed before it or after it. A revision id is no exception:
// a listing is trusted as far as the upstream that gave it, and every file
// is then verified against that listing, so a listing another hub gives
// under the same id is that hub's word, not the owner's.
//
// A repository is not bound, and its names are asked of the upstreams in
// order, when the registry does not hold it, when it was created here (by a
// push or an upload: pull-through never adds to it, see Server.resolve), and
// when its upstream field names an address that is no longer configured.
// The next mirror or sync that an upstream answers binds such a repository
// to that upstream (bind), when there are several to choose from.

// route is which upstreams may be asked about one repository, in the order
// they are asked.
type route struct {
	key string
	// held is set when the registry holds the repository, and recorded is
	// its upstream field as GetRepo shows it: empty for one created here.
	held     bool
	recorded string
	// owner is the upstream the repository is bound to; its pos is 0 when
	// it is not bound.
	owner member
	names []member
	files []member
}

// WithRegistry is the list reading, for each repository it is asked about,
// what reg records: which upstream the repository is bound to. The list a
// server uses is made this way. Without it, every repository is one the
// registry does not hold. What is remembered about each upstream is shared
// with s.
func (s *Upstreams) WithRegistry(reg *registry.Registry) *Upstreams {
	out := *s
	out.reg = reg
	return &out
}

// Rebinding is the list for a mirror that moves a repository to another
// upstream on purpose: a held repository's names are asked of the upstreams
// in order, as for one the registry does not hold, and the repository is
// bound to the one that answers. What is remembered about each upstream is
// shared with s.
func (s *Upstreams) Rebinding() *Upstreams {
	out := *s
	out.rebind = true
	return &out
}

// route is the route for the repository with key key, from what reg
// records about it. reg may be nil: the repository then counts as one the
// registry does not hold.
func (s *Upstreams) route(ctx context.Context, reg *registry.Registry, key string) (route, error) {
	if reg == nil {
		return s.routeOf(key, false, ""), nil
	}
	repo, err := reg.GetRepo(ctx, key)
	switch {
	case errors.Is(err, registry.ErrRepoNotFound):
		return s.routeOf(key, false, ""), nil
	case err != nil:
		return route{}, err
	}
	return s.routeOf(key, true, repo.Upstream), nil
}

// routeOf is the route of the repository with key key, held or not, whose
// upstream field is recorded.
func (s *Upstreams) routeOf(key string, held bool, recorded string) route {
	rt := route{key: key, held: held, recorded: recorded, names: s.members, files: s.members}
	if !held {
		return rt
	}
	if pos := s.Position(recorded); pos != 0 {
		rt.owner = s.members[pos-1]
		if !s.rebind {
			rt.names = []member{rt.owner}
		}
	}
	return rt
}

// BindingState says where the names of a repository the registry holds
// from an upstream are asked.
type BindingState string

// The states of a repository's binding.
const (
	// BindingBound: of the upstream it came from, alone.
	BindingBound BindingState = "bound"
	// BindingUnconfigured: the upstream it came from is no longer
	// configured, so it is asked of the upstreams in order, and the next
	// mirror or sync that one answers binds it to that one.
	BindingUnconfigured BindingState = "unconfigured"
)

// Binding is the binding of the repository with key key whose upstream
// field is recorded (as GetRepo shows it): the place in the list of the
// upstream it is bound to, or 0, and its state. A repository created here,
// with no upstream, has neither.
func (s *Upstreams) Binding(key, recorded string) (int, BindingState) {
	if recorded == "" {
		return 0, ""
	}
	rt := s.routeOf(key, true, recorded)
	if rt.owner.pos == 0 {
		return 0, BindingUnconfigured
	}
	return rt.owner.pos, BindingBound
}

// mayName reports whether the upstream at pos may answer for the names of
// the repository.
func (rt route) mayName(pos int) bool {
	for _, m := range rt.names {
		if m.pos == pos {
			return true
		}
	}
	return false
}

// notTheOwner is the error for a listing an upstream gave under the name of
// a repository that is bound to another: an upstream that answers a request
// for one name with another, after a rename, does not answer for a
// repository that comes from elsewhere.
func (rt route) notTheOwner(from member) error {
	return blame(fmt.Errorf("%w: %s answered for %s, which comes from %s; only that upstream is asked for its branches, tags and listings",
		ErrUpstreamNotFound, from.name(), rt.key, rt.owner.name()))
}

// explain is err, the failure of asking the route's names, with the reason
// no other upstream was asked when that is why it failed: the repository is
// bound to an upstream that failed, and others are configured.
func (s *Upstreams) explain(rt route, err error) error {
	if err == nil || s.rebind || rt.owner.pos == 0 || len(s.members) == 1 || !FromUpstream(err) || errors.Is(err, ErrUpstreamNotFound) {
		return err
	}
	return &OwnerError{Repo: rt.key, Position: rt.owner.pos, name: rt.owner.name(), Err: err}
}

// OwnerError reports that the upstream a repository is bound to failed, and
// that no other upstream was asked in its place. errors.Is and errors.As see
// the upstream's failure through it.
type OwnerError struct {
	// Repo is the repository's key.
	Repo string
	// Position is the place in the list of the upstream it comes from.
	Position int
	name     string
	Err      error
}

func (e *OwnerError) Error() string {
	return fmt.Sprintf("%v; %s comes from %s, and no other upstream is asked for its branches, tags or listings", e.Err, e.Repo, e.name)
}

func (e *OwnerError) Unwrap() error { return e.Err }

// Upstream is how the error names the upstream: its place and its host.
func (e *OwnerError) Upstream() string { return e.name }

// Rebinding says that a repository was bound to another upstream: From is
// the address it came from before, To the one it comes from now, both with
// any password masked.
type Rebinding struct {
	Repo, From, To string
}

// bind binds the repository to the upstream from, which has just answered
// for its names, when it is held, came from an upstream, and either is not
// bound (its upstream field names an address no longer configured) or is
// being rebound on purpose (Rebinding). With one upstream configured, a
// repository that is not bound is left as it is: there is nothing to
// choose between, and the field is written, as it always was, when a
// revision is recorded. It tells notify, when not nil, if it changed the
// binding; a repository is rebound once, however many ask at the same time.
func (s *Upstreams) bind(ctx context.Context, reg *registry.Registry, rt route, from member, notify func(Rebinding)) error {
	if !rt.held || rt.recorded == "" || rt.owner.pos == from.pos {
		return nil
	}
	if !s.rebind && (rt.owner.pos != 0 || len(s.members) == 1) {
		return nil
	}
	to := kit.RedactPasswords(from.up.endpoint())
	changed, err := reg.Rebind(ctx, rt.key, rt.recorded, to)
	if err != nil || !changed {
		return err
	}
	if notify != nil {
		notify(Rebinding{Repo: rt.key, From: kit.RedactPasswords(rt.recorded), To: to})
	}
	return nil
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
