// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package mirror

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/model-delivery/registry/internal/blob"
	"github.com/model-delivery/registry/internal/kit"
	"github.com/model-delivery/registry/internal/registry"
)

// Several upstreams, tried in order.
//
// The operator lists the upstreams in the order they are preferred. Every
// operation that goes upstream (a mirror, a pull-through listing or file,
// the check of a followed repository) asks them in that order, and the
// first that has what is asked for answers. For one attempt at one
// upstream, its answer is one of three kinds:
//
//   - It has it: the attempt succeeded, and nothing later is asked.
//   - It does not have it: "not found". The next upstream is asked. That is
//     an answer, not a failure: the upstream is working.
//   - It failed: it could not be reached, answered with a server error,
//     refused access, sent the registry somewhere it does not follow, sent
//     an answer that cannot be used, or sent content that did not match its
//     digest. The failure is recorded against it and the next upstream is
//     asked.
//
// Only once every upstream has been asked is the request answered with a
// failure, and with the most useful one (NoUpstreamError): "not found" if
// every upstream said so, a refusal of access if that was the worst of it,
// content that did not match its digest if any upstream sent such, and
// otherwise the first upstream failure. A failure of the registry's own (its
// disk, its database) and a request this side gave up on end the attempts
// at once: asking another upstream would not help.
//
// Names are the exception to "the first that has it": a branch or tag can
// point at different revisions on different upstreams, and order is the
// operator's stated preference. So the first upstream that has the
// repository is authoritative for its names. A later upstream is asked for
// a name only when the earlier ones do not have the repository or failed;
// an upstream that has the repository and not the name ends the search with
// "not found". A revision id names the same content everywhere, so for an
// id every upstream is asked in turn. All of this is for a repository the
// registry does not hold yet: one it holds from an upstream is bound to that
// upstream, which alone is asked for its names (route.go).
//
// A listing is taken whole from one upstream, never merged. Once a
// revision's listing is recorded, each of its files may come from any
// upstream that has the revision, because each is verified against the
// digest the listing gave.
//
// An upstream that keeps failing is remembered for a short time, so that a
// burst of requests does not each wait to rediscover it: a small breaker
// per upstream. After breakerThreshold failures of the kind that say it is
// down (it could not be reached, or answered 5xx or 429) in a row, it is
// open: skipped for breakerCooldown. Then it is half-open: the next request
// tries it, alone, and its outcome closes the breaker or opens it again.
// The breaker reads the clock it is given and runs nothing of its own. With
// one upstream configured there is nothing to skip to, and the breaker
// never opens, so a single upstream is asked every time, as it always was.

// MaxUpstreams is how many upstreams can be configured.
const MaxUpstreams = 8

const (
	// breakerThreshold is how many failures in a row of the kind that says
	// an upstream is down open its breaker.
	breakerThreshold = 3
	// breakerCooldown is how long an open breaker skips its upstream before
	// it lets one request try it again.
	breakerCooldown = 30 * time.Second
)

// BreakerState is where an upstream's breaker stands.
type BreakerState string

// The states of a breaker.
const (
	// BreakerClosed: the upstream is asked.
	BreakerClosed BreakerState = "closed"
	// BreakerOpen: the upstream has been failing and is skipped.
	BreakerOpen BreakerState = "open"
	// BreakerHalfOpen: the next request tries the upstream, alone.
	BreakerHalfOpen BreakerState = "half_open"
)

// Cause says why an attempt at one upstream failed.
type Cause string

// The causes of a failed attempt.
const (
	// CauseUnavailable: it could not be reached, or answered with a server
	// error or "too many requests". Only this cause counts towards opening
	// the breaker.
	CauseUnavailable Cause = "unavailable"
	// CauseAuth: it refused access (401 or 403).
	CauseAuth Cause = "auth"
	// CauseUnsafe: it sent the registry to an address it does not follow.
	CauseUnsafe Cause = "unsafe"
	// CauseInvalid: it answered with something that cannot be used: another
	// error status, or a document that does not parse or cannot be recorded.
	CauseInvalid Cause = "invalid"
	// CauseVerification: content it sent did not match its digest or size.
	CauseVerification Cause = "verification"
)

// Served says what an upstream provided.
type Served string

// What an upstream can provide.
const (
	// ServedListing: a revision's listing, or a repository's branches and
	// tags.
	ServedListing Served = "listing"
	// ServedFile: a file's content.
	ServedFile Served = "file"
)

// Observer is told about every attempt at an upstream, by the upstream's
// position in the list (1 for the first). The server counts these in its
// metrics. Its methods are called from many goroutines and must not block.
type Observer interface {
	// Attempted: a request was sent to the upstream.
	Attempted(pos int)
	// Skipped: the upstream was not asked, because its breaker was open.
	Skipped(pos int)
	// Failed: an attempt failed, for cause.
	Failed(pos int, cause Cause)
	// Provided: the upstream provided what was asked for.
	Provided(pos int, what Served)
}

// Upstreams is the ordered list of upstreams a registry is configured
// with, and what it remembers about each: the breaker, and the last success
// and failure. It is safe for concurrent use; the server keeps one for its
// whole life.
type Upstreams struct {
	members []member
	now     func() time.Time
	observe Observer
	// breaker is off with a single upstream (see the note at the top).
	breaker bool
	// reg, when set, is where the repositories asked about are looked up,
	// for the upstream each is bound to (route.go).
	reg *registry.Registry
	// scoped is set when any upstream has a scope (eligible).
	scoped bool
	// rebind asks a held repository's names of the upstreams in order, and
	// binds it to the one that answers (Rebinding).
	rebind bool
}

// member is one upstream of the list.
type member struct {
	// pos is its place in the list, from 1.
	pos int
	up  *Upstream
	h   *health
}

// NewUpstreams makes the list from the upstreams in order. now is the
// clock the breakers read (nil means time.Now), and observe, when not nil,
// is told about every attempt. It fails for an empty list, a list longer
// than MaxUpstreams and an address listed twice, and, when there are
// several, for an address that is not an http or https URL. A single
// upstream's address is taken as it is, as it always was: a malformed one
// fails each request that would use it, with an error that says so.
func NewUpstreams(list []*Upstream, now func() time.Time, observe Observer) (*Upstreams, error) {
	if len(list) == 0 {
		return nil, errors.New("no upstream is configured")
	}
	if len(list) > MaxUpstreams {
		return nil, fmt.Errorf("%d upstreams are configured; at most %d can be", len(list), MaxUpstreams)
	}
	if now == nil {
		now = time.Now
	}
	s := &Upstreams{now: now, observe: observe, breaker: len(list) > 1}
	seen := map[string]int{}
	for i, up := range list {
		u, err := url.Parse(up.endpoint())
		if len(list) > 1 && (err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "") {
			return nil, fmt.Errorf("upstream %d, %q, is not an http or https URL", i+1, up.Endpoint)
		}
		if first, twice := seen[up.endpoint()]; twice {
			return nil, fmt.Errorf("upstream %d is upstream %d again (%s)", i+1, first, Redacted(up.endpoint()))
		}
		seen[up.endpoint()] = i + 1
		if err := checkScope(up.Scope); err != nil {
			return nil, fmt.Errorf("the scope of upstream %d: %w", i+1, err)
		}
		s.scoped = s.scoped || len(up.Scope) > 0
		s.members = append(s.members, member{pos: i + 1, up: up, h: &health{state: BreakerClosed}})
	}
	return s, nil
}

// Single is the list of one upstream: what the functions that take one
// upstream use. Its breaker never opens and errors are the upstream's own.
func Single(up *Upstream) *Upstreams {
	return &Upstreams{now: time.Now, members: []member{{pos: 1, up: up, h: &health{state: BreakerClosed}}}}
}

// Len is how many upstreams there are.
func (s *Upstreams) Len() int { return len(s.members) }

// WithFirstToken is the list with token in place of the first upstream's
// own, for one request (a mirror request that supplies its own token). The
// others keep their own tokens, so the supplied one goes to the first
// upstream and nowhere else. What is remembered about each upstream is
// shared with s.
func (s *Upstreams) WithFirstToken(token string) *Upstreams {
	out := *s
	out.members = append([]member(nil), s.members...)
	first := *out.members[0].up
	first.Token = token
	out.members[0].up = &first
	return &out
}

// Position is the place in the list, from 1, of the upstream whose address
// is endpoint; 0 when no configured upstream has that address. An address
// is recorded with its password masked (Plan.Upstream), so the two are
// compared that way.
func (s *Upstreams) Position(endpoint string) int {
	endpoint = kit.RedactPasswords(strings.TrimRight(endpoint, "/"))
	if endpoint == "" {
		return 0
	}
	for _, m := range s.members {
		if kit.RedactPasswords(m.up.endpoint()) == endpoint {
			return m.pos
		}
	}
	return 0
}

// member is the upstream at pos (from 1), if there is one.
func (s *Upstreams) member(pos int) (member, bool) {
	if pos < 1 || pos > len(s.members) {
		return member{pos: pos, up: &Upstream{}}, false
	}
	return s.members[pos-1], true
}

// Status is what is known about one upstream, without its token.
type Status struct {
	// Position is its place in the list, from 1.
	Position int `json:"position"`
	// URL is its address, with any password in it masked.
	URL string `json:"url"`
	// Token says whether a token is configured for it.
	Token bool `json:"token"`
	// Scope is its scope: the patterns of the repositories it is asked
	// about; absent when it has none.
	Scope   []string     `json:"scope,omitempty"`
	Breaker BreakerState `json:"breaker"`
	// LastSuccess is when it last answered, with what was asked for or with
	// "not found"; zero if it has not since the server started.
	LastSuccess time.Time `json:"last_success,omitzero"`
	// LastFailure is when an attempt at it last failed, and LastFailureCause
	// and LastFailureReason say why, in words that name no repository.
	LastFailure       time.Time `json:"last_failure,omitzero"`
	LastFailureCause  Cause     `json:"last_failure_cause,omitempty"`
	LastFailureReason string    `json:"last_failure_reason,omitempty"`
}

// Status is the state of every upstream, in order.
func (s *Upstreams) Status() []Status {
	now := s.now()
	out := make([]Status, len(s.members))
	for i, m := range s.members {
		m.h.mu.Lock()
		out[i] = Status{Position: m.pos, URL: Redacted(m.up.endpoint()), Token: m.up.Token != "", Scope: m.up.Scope,
			Breaker: m.h.effective(now), LastSuccess: m.h.lastSuccess,
			LastFailure: m.h.lastFailure, LastFailureCause: m.h.lastCause, LastFailureReason: m.h.lastReason}
		m.h.mu.Unlock()
	}
	return out
}

// Redacted is an upstream address as it may be shown and logged: with any
// password in it masked.
func Redacted(endpoint string) string {
	if _, err := url.Parse(endpoint); err != nil {
		return "(an address that is not a URL)"
	}
	return kit.RedactPasswords(endpoint)
}

// name is how an upstream is named in an error: its place and its host,
// never anything that could carry a secret.
func (m member) name() string {
	host := "?"
	if u, err := url.Parse(m.up.endpoint()); err == nil {
		host = u.Host
	}
	return fmt.Sprintf("upstream %d (%s)", m.pos, host)
}

// health is what is remembered about one upstream.
type health struct {
	mu sync.Mutex
	// state is the breaker's; an open one becomes half-open when its time
	// is up and a request arrives (allow).
	state    BreakerState
	failures int // of the kind that counts, in a row
	openedAt time.Time
	// probing is set while the one request a half-open breaker lets through
	// is in flight.
	probing bool

	lastSuccess, lastFailure time.Time
	lastCause                Cause
	lastReason               string
}

// effective is the state as it stands at now: an open breaker whose time
// is up is half-open. The caller holds mu.
func (h *health) effective(now time.Time) BreakerState {
	if h.state == BreakerOpen && now.Sub(h.openedAt) >= breakerCooldown {
		return BreakerHalfOpen
	}
	return h.state
}

// allow says whether an attempt may be made now, and whether it is the one
// request of a half-open breaker.
func (h *health) allow(now time.Time, enabled bool) (ok, probe bool) {
	if !enabled {
		return true, false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	switch h.effective(now) {
	case BreakerClosed:
		return true, false
	case BreakerHalfOpen:
		h.state = BreakerHalfOpen
		if h.probing {
			return false, false
		}
		h.probing = true
		return true, true
	}
	return false, false
}

// answered records an attempt the upstream answered, with what was asked
// for or with "not found", or with a failure that does not say it is down:
// it is reachable, so the breaker closes.
func (h *health) answered(now time.Time, probe bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lastSuccess = now
	h.closeBreaker(probe)
}

func (h *health) closeBreaker(probe bool) {
	h.failures, h.state = 0, BreakerClosed
	if probe {
		h.probing = false
	}
}

// failed records a failed attempt. Only a failure that says the upstream is
// down counts towards opening the breaker.
func (h *health) failed(now time.Time, cause Cause, reason string, probe, enabled bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lastFailure, h.lastCause, h.lastReason = now, cause, reason
	if cause != CauseUnavailable {
		h.closeBreaker(probe)
		return
	}
	h.failures++
	if probe {
		h.probing = false
	}
	if enabled && (probe || h.failures >= breakerThreshold) {
		h.state, h.openedAt = BreakerOpen, now
	}
}

// abandoned records an attempt that ended without telling anything about
// the upstream: the request was given up on, or the registry failed.
func (h *health) abandoned(probe bool) {
	if !probe {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.probing = false
}

// errRecentlyFailing is what an upstream skipped by its breaker counts as.
var errRecentlyFailing = unavailable{err: errors.New("skipped: it has been failing, and is tried again shortly")}

// causeOf is the cause of a failed attempt whose error the upstream caused.
func causeOf(err error) Cause {
	switch {
	case errors.Is(err, ErrUpstreamAuth):
		return CauseAuth
	case errors.Is(err, ErrUnsafeUpstream):
		return CauseUnsafe
	case errors.Is(err, blob.ErrMismatch):
		return CauseVerification
	case errors.As(err, new(unavailable)):
		return CauseUnavailable
	}
	return CauseInvalid
}

// reasonFor describes a failure for the upstream's status: what kind of
// failure it was, in words that name no repository, path or address.
func reasonFor(cause Cause, err error) string {
	switch cause {
	case CauseUnavailable:
		var u unavailable
		if errors.As(err, &u) && u.status != 0 {
			return fmt.Sprintf("it answered %d", u.status)
		}
		return "it could not be reached"
	case CauseAuth:
		return "it refused access"
	case CauseUnsafe:
		return "it pointed the registry at an address the registry does not follow"
	case CauseVerification:
		return "it sent content that did not match its digest"
	}
	return "it sent an answer the registry could not use"
}

// Attempt is one upstream's part in a request that no upstream could
// answer.
type Attempt struct {
	// Position is the upstream's place in the list.
	Position int
	// Err is what it answered, or errRecentlyFailing if it was skipped.
	Err error
	// name is how the upstream is named in the message.
	name string
}

// NoUpstreamError reports that every upstream was asked and none provided
// what was asked for. Its message names each upstream by its place and host
// with what it answered. errors.Is and errors.As see the most useful of the
// answers (Decisive), so the request is answered as that one would be:
// "not found" only if every upstream said so; a refusal of access if that
// was the worst of it; content that did not match its digest if any
// upstream sent such; and otherwise the first upstream failure.
type NoUpstreamError struct {
	// What is what was asked for, as named in the message.
	What     string
	Attempts []Attempt
	// Decisive is the answer the error stands for.
	Decisive error
}

func (e *NoUpstreamError) Error() string {
	parts := make([]string, len(e.Attempts))
	for i, a := range e.Attempts {
		parts[i] = a.name + ": " + a.Err.Error()
	}
	return fmt.Sprintf("no upstream could provide %s: %s", e.What, strings.Join(parts, "; "))
}

func (e *NoUpstreamError) Unwrap() error { return e.Decisive }

// noUpstream builds the error for attempts that all failed: the first
// content that did not match its digest, which is the one to look into,
// else the first other failure, else the first refusal of access, else the
// first "not found".
func noUpstream(what string, attempts []Attempt) error {
	var mismatch, failure, auth error
	for _, a := range attempts {
		switch {
		case errors.Is(a.Err, ErrUpstreamNotFound):
		case errors.Is(a.Err, ErrUpstreamAuth):
			if auth == nil {
				auth = a.Err
			}
		case errors.Is(a.Err, blob.ErrMismatch):
			if mismatch == nil {
				mismatch = a.Err
			}
		case failure == nil:
			failure = a.Err
		}
	}
	decisive := attempts[0].Err
	switch {
	case mismatch != nil:
		decisive = mismatch
	case failure != nil:
		decisive = failure
	case auth != nil:
		decisive = auth
	}
	return blame(&NoUpstreamError{What: what, Attempts: attempts, Decisive: blame(decisive)})
}

// next says, for an attempt that failed with err, whether the next upstream
// is asked. A request given up on, or a failure of the registry's own, ends
// the attempts; so does stop, the caller's rule for an answer that settles
// the matter (a name an authoritative upstream does not have).
type stopRule func(err error) bool

// try runs attempt against each upstream in order, as the note at the top
// of this file says, until one succeeds. what names what is asked for, in
// the error when none does. It returns the upstream that succeeded.
//
// With one upstream configured, its error is returned as it is.
func (s *Upstreams) try(ctx context.Context, order []member, what string, stop stopRule, attempt func(m member) error) (member, error) {
	if len(order) == 0 {
		// The routes' callers say why there is none (Upstreams.unasked);
		// this is a backstop.
		return member{}, blame(fmt.Errorf("%w: no upstream may be asked for %s", ErrUpstreamNotFound, what))
	}
	var attempts []Attempt
	for _, m := range order {
		ok, probe := m.h.allow(s.now(), s.breaker)
		if !ok {
			s.skipped(m.pos)
			attempts = append(attempts, Attempt{Position: m.pos, Err: errRecentlyFailing, name: m.name()})
			continue
		}
		s.attempted(m.pos)
		err := attempt(m)
		switch {
		case err == nil:
			m.h.answered(s.now(), probe)
			return m, nil
		case ctx.Err() != nil || !FromUpstream(err):
			m.h.abandoned(probe)
			return m, err
		case errors.Is(err, ErrUpstreamNotFound):
			m.h.answered(s.now(), probe)
		default:
			cause := causeOf(err)
			m.h.failed(s.now(), cause, reasonFor(cause, err), probe, s.breaker)
			s.failed(m.pos, cause)
		}
		if len(s.members) == 1 {
			return m, err
		}
		attempts = append(attempts, Attempt{Position: m.pos, Err: err, name: m.name()})
		if stop != nil && stop(err) {
			break
		}
	}
	return member{}, noUpstream(what, attempts)
}

func (s *Upstreams) attempted(pos int) {
	if s.observe != nil {
		s.observe.Attempted(pos)
	}
}

func (s *Upstreams) skipped(pos int) {
	if s.observe != nil {
		s.observe.Skipped(pos)
	}
}

func (s *Upstreams) failed(pos int, cause Cause) {
	if s.observe != nil {
		s.observe.Failed(pos, cause)
	}
}

func (s *Upstreams) provided(pos int, what Served) {
	if s.observe != nil {
		s.observe.Provided(pos, what)
	}
}
