// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/model-delivery/registry/internal/blob"
	"github.com/model-delivery/registry/internal/kit"
	"github.com/model-delivery/registry/internal/metrics"
	"github.com/model-delivery/registry/internal/mirror"
	"github.com/model-delivery/registry/internal/registry"
)

// Pull-through caching: when a client asks for something the registry does
// not hold, get it from the upstream hub, store it, and then answer.
//
// It works at two levels, and neither fetches more than was asked for:
//
//   - A revision the registry has never seen is recorded from the upstream's
//     file listing: every path, size and digest, and no content. That is one
//     small request, so listings and file metadata answer at once.
//   - A file's content is fetched the first time a client downloads that
//     file, verified against the digest in the listing, and stored. A
//     client that wants one file of a large repository costs one file.
//
// Three properties matter:
//
//   - A fetch belongs to the server, not to the request that started it. A
//     large file takes minutes, and clients give up sooner than that. If the
//     client disconnects the fetch carries on, and the next request for the
//     same thing joins it instead of starting another. What does end a fetch
//     is the server stopping: Server.Shutdown cancels every job and waits
//     for it, so none is still writing when the registry is closed.
//   - Nothing unverified is stored, and no client is handed a whole file
//     that was not verified. A stored file is served only after all of it
//     matched its digest. A file still being fetched is sent to the clients
//     waiting for it as it arrives, all but its end, which is held back
//     until the digest has been checked (stream.go has the rule and what
//     follows from it).
//   - What the registry already holds is served as is. Pull-through fills
//     gaps; it never refreshes a branch that has moved upstream.
//     `modelctl mirror` does that, and also fetches a whole revision at
//     once, which is what guarantees it is available offline.

// errUpstream wraps a pull-through failure that is the upstream's or the
// network's doing, so it is reported as a gateway error, not as "not found".
// Only a failure mirror.FromUpstream vouches for is wrapped in it; one of
// the registry's own is an errInternal.
type errUpstream struct{ err error }

func (e errUpstream) Error() string { return "could not fetch from upstream: " + e.err.Error() }
func (e errUpstream) Unwrap() error { return e.err }

// errPullBusy refuses a new fetch while too many are already waiting.
var errPullBusy = errors.New("the registry is busy fetching other files from upstream; try again in a minute")

// errShuttingDown is what a fetch ends with when the server stops under it,
// and what a request that would start one is told from then on.
var errShuttingDown = errors.New("the registry is shutting down; try again in a minute")

// errFetchStalled ends a file fetch that no request was waiting for and
// that had read nothing from the upstream for pullStallTimeout. It is the
// upstream's failure (errUpstream): it stopped sending.
var errFetchStalled = fmt.Errorf("the upstream sent nothing for %s while no client was waiting for the file, so the fetch was stopped; ask for the file again", pullStallTimeout)

// errFileTooLarge refuses a file over the operator's pull-through limit.
type errFileTooLarge struct {
	repo, path  string // repo is the repository's key
	size, limit int64
}

func (e errFileTooLarge) Error() string {
	return fmt.Sprintf("%s is %s, more than this registry fetches on demand (REGISTRY_PULL_THROUGH_MAX_FILE_BYTES is %d): "+
		"raise that setting, or fetch the file ahead of time with `%s`", e.path, kit.HumanBytes(e.size), e.limit, mirrorCommand(e.repo))
}

// errRegistryFull refuses a new file fetch that would take what the
// registry stores past the operator's bound on it. It does not clear by
// itself: an operator frees space or raises the bound.
type errRegistryFull struct {
	path        string
	size, limit int64
}

func (e errRegistryFull) Error() string {
	return fmt.Sprintf("registry full: fetching %s (%s) would take what this registry stores past REGISTRY_PULL_THROUGH_MAX_TOTAL_BYTES (%s); "+
		"files it already holds are still served. An operator can free space with `modelctl gc` (after `modelctl delete` of what is no longer needed) or raise that setting",
		e.path, kit.HumanBytes(e.size), kit.HumanBytes(e.limit))
}

const (
	// How long an upstream "not found" is remembered, so a client retrying
	// a wrong name does not turn into a stream of upstream requests.
	missTTL = time.Minute
	// How many remembered misses are kept before they are all dropped. It
	// bounds memory; forgetting them early only costs an upstream request.
	maxRememberedMisses = 10_000
	// How many file fetches may run at once, unless the operator says
	// otherwise (--pull-through-concurrency). Syncs share these slots.
	defaultPullConcurrency = 4
	// How many revision listings may be asked for at once. A listing is one
	// small request, and it has slots of its own so that it never waits
	// behind file fetches, which can each run for hours.
	maxConcurrentListings = 8
	// How many more jobs may wait for a slot. A job outlives the request
	// that started it, so without a bound a client could queue any number
	// of them by asking and hanging up.
	maxWaitingPulls = 64
	// The most time one job may take, once it has a slot, before it is
	// abandoned, unless the operator says otherwise (--pull-through-timeout).
	defaultPullTimeout = 12 * time.Hour
	// How long a file fetch that no request is waiting for may read nothing
	// from the upstream before it is stopped (puller.checkStalls). Once the
	// upstream has sent the whole file, what is left is the registry's own
	// work, and is not timed by this.
	pullStallTimeout = 5 * time.Minute
	// How often the running fetches are looked at for one that has stalled.
	stallCheckPeriod = 30 * time.Second
	// The longest "repository@revision" that is looked up or remembered as a
	// miss. Valid names are shorter; this bounds what a request can make the
	// registry keep.
	maxPullKey = 512
	// How many files may be distrusted one by one (puller.distrust) before
	// all are. It bounds memory; an entry is one failed fetch.
	maxDistrusted = 10_000
)

type puller struct {
	reg *registry.Registry
	// upstreams is the server's, asked in order (mirror.Upstreams).
	upstreams *mirror.Upstreams
	allow     []string
	// maxFileBytes is the largest file fetched on demand; 0 means no limit.
	maxFileBytes int64
	// maxTotalBytes bounds what the registry stores, as far as fetching on
	// demand goes: a new file fetch that would take it past this is refused
	// (errRegistryFull). 0 means no bound. See admitFetch.
	maxTotalBytes int64
	// stream sends a file to the clients waiting for it while it is being
	// fetched (stream.go). Off, a file is only served once it is stored.
	stream bool
	log    *slog.Logger
	// ctx is the lifetime every job runs on: the server's, which ends at
	// Server.Shutdown. It is never a request's.
	ctx context.Context
	now func() time.Time
	// m counts what the coordinator does; its zero value counts nothing.
	m pullMetrics
	// timeout is the most time one job may take once it has a slot.
	timeout time.Duration
	// watched is closed when the loop that looks for stalled fetches has
	// ended; nil when there is none (watch).
	watched chan struct{}

	mu sync.Mutex
	// The jobs in progress, of each kind, by what they fetch. A file fetch
	// yields nothing but success or failure; a listing yields the id the
	// revision was stored under.
	fileJobs    map[string]*pullJob[struct{}]
	listingJobs map[string]*pullJob[string]
	running     int // jobs of either kind that have not finished
	waiting     int // of those, the ones that do not hold a slot yet
	misses      map[string]time.Time
	// distrusted is the files, by ETag, of which bytes were sent to a client
	// and then never verified; distrustAll stands in for the set once it is
	// full. See puller.distrust.
	distrusted  map[string]struct{}
	distrustAll bool
	// closed is set when the server stops: no job starts after it.
	closed bool
	// drained is closed once closed is set and no job is left.
	drained  chan struct{}
	allGone  sync.Once
	slots    *slotPool // file fetches in progress, shared with syncs
	listings *slotPool // revision listings in progress, shared with syncs

	// What the registry stores, as admitFetch reckons it: counted, the bytes
	// of every blob as the database had them at countedAt; fetchedSince,
	// what fetches have stored since; reserved, the sizes of the file
	// fetches under way. countMu lets one request at a time count.
	countMu      sync.Mutex
	counted      int64
	countedAt    time.Time
	fetchedSince int64
	reserved     int64
}

// pullJob is one fetch in progress, shared by every request that wants
// what it fetches. result and err are what its work returned; they are set
// by the job's own goroutine before done is closed and are read only after.
type pullJob[T any] struct {
	done   chan struct{}
	result T
	err    error
	// tail follows a file fetch's download, for the requests that are sent
	// the file while it arrives. It is nil for a listing and when streaming
	// is off.
	tail *blob.Tail
	// ended, when set, is called with the job's error once its work is
	// over, before anyone waiting on done is released. ctx is for its log
	// lines.
	ended func(ctx context.Context, err error)
	// admit, when set, is asked under the coordinator's lock whether the
	// job may start, and only when it would start: a request that joins a
	// job already under way is never refused by it. release undoes what
	// admit took, under the same lock, when the job is taken off the books.
	admit   func() error
	release func()

	// vouched is set once a request with a token, or a sync, wants what the
	// job fetches; the job then may take any slot (slotPool).
	vouched atomic.Bool
	// What checkStalls looks at, under the coordinator's lock: attending,
	// how many requests are waiting for the job or being sent what it
	// fetches; progress, what it has read from the upstream, which is nil
	// for a listing; stop, which ends the job, set once it has a slot; and
	// seenRead and seenAt, what progress was the last time it moved, or the
	// last time someone was waiting, and when.
	attending int
	progress  *mirror.Progress
	stop      context.CancelCauseFunc
	seenRead  int64
	seenAt    time.Time
	// started and finished, when set, count the job: started when it is
	// taken on, which a request that joins an existing job does not do
	// again, and finished with how it ended.
	started  *metrics.Counter
	finished func(err error)
	// origin is the ids of the request that started the job (jobIDs), which
	// its log lines carry. They are copied: the job never holds the
	// request's context.
	origin logIDs
	// via is the registries the request that started the job had passed
	// through (loop.go), which the job's upstream requests pass on.
	via []string
}

// newJob returns a job that has not started.
func newJob[T any]() *pullJob[T] { return &pullJob[T]{done: make(chan struct{})} }

// wait returns the job's result once it has finished, or ctx's error if ctx
// ends first; the job carries on either way.
func (j *pullJob[T]) wait(ctx context.Context) (T, error) {
	select {
	case <-j.done:
		return j.result, j.err
	case <-ctx.Done():
		var none T
		return none, ctx.Err()
	}
}

// newPuller builds a coordinator whose jobs run until they finish. The
// server gives it its own lifetime and clock (see New).
func newPuller(reg *registry.Registry, upstreams *mirror.Upstreams, allow []string, maxFileBytes int64, log *slog.Logger) *puller {
	return &puller{
		reg: reg, upstreams: upstreams, allow: allow, maxFileBytes: maxFileBytes, log: log,
		ctx: context.Background(), now: time.Now, timeout: defaultPullTimeout,
		fileJobs: map[string]*pullJob[struct{}]{}, listingJobs: map[string]*pullJob[string]{},
		misses: map[string]time.Time{}, distrusted: map[string]struct{}{},
		drained:  make(chan struct{}),
		slots:    newSlotPool(defaultPullConcurrency),
		listings: newSlotPool(maxConcurrentListings),
	}
}

// gauges is what the coordinator is doing now, for the metrics: the jobs
// running (waiting for a slot or not), those waiting, and the files it
// distrusts.
func (p *puller) gauges() (running, waiting, distrusted int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.running, p.waiting, len(p.distrusted)
}

// allowed reports whether the repository with key repo may be fetched on
// demand. With no patterns configured, every repository may, models and
// datasets. The patterns are those of mirror.MatchAny, which an upstream's
// scope uses too: "meta-llama/*" or "*/*-GGUF" name models only, as they
// always have, and "datasets/meta-llama/*" or "datasets/*/*" name datasets.
func (p *puller) allowed(repo string) bool {
	return len(p.allow) == 0 || mirror.MatchAny(p.allow, repo)
}

// shareListing runs the fetch of a revision listing once per key however
// many callers ask for it at the same time, on the server's lifetime, and
// lets each caller wait only as long as its own ctx lives. It takes its
// slot from the listings' own pool and yields the id the revision is
// stored under.
func (p *puller) shareListing(ctx context.Context, key string, work func(ctx context.Context) (string, error)) (string, error) {
	fresh := newJob[string]()
	fresh.started = p.m.listingsStarted
	fresh.finished = func(err error) { p.m.listings.With(pullOutcome(err, true)).Inc() }
	return shareJob(ctx, p, p.listingJobs, p.listings, key, fresh, work)
}

// shareJob is what every shared job has in common: it joins the job
// for key among jobs, or starts fresh as that job, taking its slot from
// pool, and waits for the result as long as ctx lives.
func shareJob[T any](ctx context.Context, p *puller, jobs map[string]*pullJob[T], pool *slotPool, key string, fresh *pullJob[T], work func(ctx context.Context) (T, error)) (T, error) {
	fresh.origin, fresh.via = jobIDs(ctx), mirror.Via(ctx)
	job, err := joinJob(ctx, p, jobs, pool, key, fresh, work)
	if err != nil {
		var none T
		return none, err
	}
	return job.wait(ctx)
}

// joinJob returns the job for key among jobs without waiting for it. If
// there is none it starts fresh as that job, running work with a slot from
// pool; otherwise fresh and work are not used. The request whose context
// ctx is counts as waiting for the job until ctx ends, and a request with a
// token vouches for it (slotPool).
func joinJob[T any](ctx context.Context, p *puller, jobs map[string]*pullJob[T], pool *slotPool, key string, fresh *pullJob[T], work func(ctx context.Context) (T, error)) (*pullJob[T], error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if job := jobs[key]; job != nil {
		p.attend(ctx, pool, job.attendance())
		return job, nil
	}
	switch {
	case p.closed:
		return nil, errShuttingDown
	case p.waiting >= maxWaitingPulls:
		p.m.queueFull.Inc()
		return nil, errPullBusy
	}
	job := fresh
	if job.admit != nil {
		if err := job.admit(); err != nil {
			return nil, err
		}
	}
	p.waiting++
	p.running++
	jobs[key] = job
	job.started.Inc()
	p.attend(ctx, pool, job.attendance())
	// Deliberately not the request's context: the fetch must outlive the
	// request that started it (see the note at the top of this file).
	go func() {
		job.err = p.do(pool, job.origin, job.vouched.Load, func(stop context.CancelCauseFunc) {
			p.mu.Lock()
			job.stop, job.seenAt = stop, p.now()
			p.mu.Unlock()
		}, func(ctx context.Context) (err error) {
			job.result, err = work(mirror.WithVia(ctx, job.via))
			return err
		})
		if job.ended != nil {
			job.ended(withLogIDs(p.ctx, job.origin), job.err)
		}
		if job.finished != nil {
			job.finished(job.err)
		}
		p.finish(func() {
			if job.release != nil {
				job.release()
			}
			delete(jobs, key)
			close(job.done)
		})
	}()
	return job, nil
}

// attendance is what joinJob and attend need of a job of any kind.
func (j *pullJob[T]) attendance() attendance {
	return attendance{count: &j.attending, vouched: &j.vouched}
}

type attendance struct {
	count   *int
	vouched *atomic.Bool
}

// attend counts the request whose context ctx is as waiting for a job
// until ctx ends, and lets the job take any slot of pool if the request
// presented a token. The caller holds p.mu.
func (p *puller) attend(ctx context.Context, pool *slotPool, a attendance) {
	if vouchedFor(ctx) && !a.vouched.Swap(true) {
		pool.nudge()
	}
	*a.count++
	context.AfterFunc(ctx, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		*a.count--
	})
}

// do is the body of a job's goroutine: wait for a slot in pool, then run
// work on the server's lifetime with the job's time limit, and with origin
// for its log lines. vouched says whether the job may take any slot
// (slotPool). running is handed what stops the job once it has a slot,
// and nil once its work is over.
//
// TestServeStopsItsOwnWorkBeforeTheRegistryCloses finds the jobs still
// running by this method's name in their stacks; rename it there too.
func (p *puller) do(pool *slotPool, origin logIDs, vouched func() bool, running func(stop context.CancelCauseFunc), work func(ctx context.Context) error) error {
	release, err := pool.take(p.ctx, vouched)
	if err == nil {
		defer release()
	}
	p.mu.Lock()
	p.waiting--
	p.mu.Unlock()
	if p.ctx.Err() != nil {
		return errShuttingDown
	}
	// The time limit starts here, with the slot in hand: time spent queued
	// behind other jobs does not count against this one.
	stoppable, stop := context.WithCancelCause(p.ctx)
	defer stop(nil)
	ctx, cancel := context.WithTimeout(stoppable, p.timeout)
	defer cancel()
	running(stop)
	err = work(withLogIDs(ctx, origin))
	running(nil)
	switch {
	case err != nil && p.ctx.Err() != nil:
		// Whatever the work failed with, the reason is that the server stopped.
		return errShuttingDown
	case err != nil && errors.Is(context.Cause(stoppable), errFetchStalled):
		return errUpstream{errFetchStalled}
	}
	return err
}

// watch looks for stalled fetches on every tick until the server stops;
// stopTicks is called then. puller.wait waits for it.
func (p *puller) watch(ticks <-chan time.Time, stopTicks func()) {
	p.watched = make(chan struct{})
	go func() {
		defer close(p.watched)
		defer stopTicks()
		for {
			select {
			case <-ticks:
				p.checkStalls()
			case <-p.ctx.Done():
				return
			}
		}
	}()
}

// checkStalls stops each file fetch that no request is waiting for and
// that has read nothing from the upstream for pullStallTimeout, by the
// clock p.now. Such a fetch holds a slot for nobody: its upstream has
// stopped sending, and the request that started it has gone. A fetch with
// a request waiting is left alone (that request's client decides how long
// it waits), and so is one whose upstream has sent the whole file.
func (p *puller) checkStalls() {
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	for key, job := range p.fileJobs {
		if job.stop == nil || job.progress == nil {
			continue // not running yet
		}
		read := job.progress.Read()
		if job.attending > 0 || read != job.seenRead || job.progress.Done() || now.Before(job.seenAt) {
			job.seenRead, job.seenAt = read, now
			continue
		}
		if now.Sub(job.seenAt) < pullStallTimeout {
			continue
		}
		job.stop(errFetchStalled)
		job.stop = nil
		p.m.stalled.Inc()
		p.log.WarnContext(withLogIDs(p.ctx, job.origin), "stopped a pull-through fetch: no client was waiting for it and the upstream had sent nothing",
			"fetch", key, "for", pullStallTimeout.String(), "read", read)
	}
}

// finish takes a job off the books. forget removes it from its map and
// releases whoever waits on it; it runs under the lock, so a request that
// finds no job starts a new one and never joins one that has ended. It is
// the last thing a job's goroutine does.
func (p *puller) finish(forget func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	forget()
	p.running--
	if p.closed && p.running == 0 {
		p.allGone.Do(func() { close(p.drained) })
	}
}

// wait stops new jobs from starting and returns when the last one running
// has finished, or with ctx's error. The caller cancels the jobs' lifetime
// first (Server.Shutdown), or this waits for them to run to the end.
func (p *puller) wait(ctx context.Context) error {
	p.mu.Lock()
	p.closed = true
	left := p.running
	if left == 0 {
		p.allGone.Do(func() { close(p.drained) })
	}
	p.mu.Unlock()
	select {
	case <-p.drained:
	case <-ctx.Done():
		return fmt.Errorf("%d pull-through fetches had not stopped: %w", left, ctx.Err())
	}
	if p.watched != nil {
		select {
		case <-p.watched:
		case <-ctx.Done():
			return fmt.Errorf("the check for stalled pull-through fetches had not stopped: %w", ctx.Err())
		}
	}
	return nil
}

// ensure records repo@rev from the upstream's listing if the registry does
// not hold it. It returns the id the revision is stored under, which is
// the upstream's canonical id and can differ from repo after a rename.
func (p *puller) ensure(ctx context.Context, repo, rev string) (string, error) {
	key := repo + "@" + rev
	if len(key) > maxPullKey {
		return "", fmt.Errorf("%w: %s", mirror.ErrUpstreamNotFound, repo)
	}
	p.mu.Lock()
	if until, missed := p.misses[key]; missed {
		if p.now().Before(until) {
			p.mu.Unlock()
			return "", fmt.Errorf("%w: %s@%s", mirror.ErrUpstreamNotFound, repo, rev)
		}
		delete(p.misses, key)
	}
	p.mu.Unlock()

	return p.shareListing(ctx, jobKey(ctx, key), func(ctx context.Context) (string, error) {
		// A request that missed locally just before another job recorded
		// this revision arrives here after that job has gone. Look again
		// before asking the upstream a second time.
		if c, err := p.reg.Resolve(ctx, repo, rev); err == nil {
			return c.Key(), nil
		}
		plan, err := mirror.PrepareFrom(ctx, p.upstreams, repo, rev)
		if err != nil {
			if errors.Is(err, mirror.ErrUpstreamNotFound) {
				if len(mirror.Via(ctx)) > 0 {
					// An upstream may have said so only because of the chain
					// (loop.go), so it is not the answer for anyone else.
					return "", err
				}
				p.mu.Lock()
				if len(p.misses) > maxRememberedMisses {
					clear(p.misses)
				}
				p.misses[key] = p.now().Add(missTTL)
				p.mu.Unlock()
				return "", err
			}
			p.log.WarnContext(ctx, "pull-through could not resolve upstream", "repo", repo, "revision", rev, "error", err)
			return "", err
		}
		// The upstream answers with its canonical id, which differs from
		// what was asked for after a rename. The allow list covers the name
		// the revision is stored under, not only the one in the request.
		if plan.Repo != repo && !p.allowed(plan.Repo) {
			return "", fmt.Errorf("%w: %s is named %s upstream, which pull-through is not allowed to fetch",
				mirror.ErrUpstreamNotFound, repo, plan.Repo)
		}
		if plan.Repo != repo {
			if stored, held, err := p.underHeldName(ctx, repo, plan.Repo, rev); held || err != nil {
				return stored, err
			}
		}
		c, err := plan.RecordLazy(ctx, p.reg)
		if errors.Is(err, registry.ErrBranchHeld) || errors.Is(err, mirror.ErrUpstreamNotFound) {
			// A mirror, a sync or a job for another registry's question
			// (jobKey) recorded the branch, or the repository from another
			// upstream, since this job looked. It stays as it is, and is the
			// answer.
			if held, err := p.reg.Resolve(ctx, plan.Repo, rev); err == nil {
				return held.Key(), nil
			}
		}
		if err != nil {
			p.log.WarnContext(ctx, "pull-through could not record the revision", "repo", plan.Repo, "sha", plan.Info.SHA, "error", err)
			return "", err
		}
		p.m.recorded.Inc()
		p.log.InfoContext(ctx, "pull-through recorded a revision; its files are fetched on demand", "repo", c.Key(), "revision", rev,
			"sha", c.SHA, "files", len(plan.Entries), "bytes", plan.Bytes(), "upstream", plan.UpstreamPosition())
		return c.Key(), nil
	})
}

// underHeldName handles a request for repo that the upstream answered under
// another name, canonical, when the registry already holds a repository of
// that name: held reports whether it does. Pull-through does not refresh a
// repository it holds, and another name is no way around that. The request
// is answered from what the registry holds under canonical if rev resolves
// there already (a branch at the registry's revision, a tag, a revision
// id); otherwise it is "not found", and nothing is recorded either way. A
// repository created here is never answered for under another name.
func (p *puller) underHeldName(ctx context.Context, repo, canonical, rev string) (stored string, held bool, err error) {
	r, err := p.reg.GetRepo(ctx, canonical)
	switch {
	case errors.Is(err, registry.ErrRepoNotFound):
		return "", false, nil
	case err != nil:
		return "", true, err
	}
	if r.Upstream != "" {
		if c, err := p.reg.Resolve(ctx, canonical, rev); err == nil {
			return c.Key(), true, nil
		}
	}
	p.log.InfoContext(ctx, "pull-through did not fetch a revision: the upstream names the repository differently, the registry already holds it under that name, and pull-through does not add to a repository it holds under another name",
		"repo", repo, "canonical", canonical, "revision", rev)
	return "", true, fmt.Errorf("%w: %s is named %s upstream, which the registry already holds; pull-through does not add to it under another name",
		mirror.ErrUpstreamNotFound, repo, canonical)
}

// ensureFile fetches the content of one pending file of revision c, and
// returns once it is stored or the fetch has failed.
func (p *puller) ensureFile(ctx context.Context, c registry.Commit, f registry.File) error {
	job, err := p.fetchFile(ctx, c, f)
	if err != nil {
		return err
	}
	_, err = job.wait(ctx)
	return err
}

// fetchFile starts the fetch of one pending file of revision c, or joins
// the one in progress, and returns its job without waiting for it. With
// streaming on, the job has a tail that requests can follow.
func (p *puller) fetchFile(ctx context.Context, c registry.Commit, f registry.File) (*pullJob[struct{}], error) {
	repo, err := p.reg.GetRepo(ctx, c.Key())
	if err != nil {
		return nil, err
	}
	if repo.Upstream == "" {
		return nil, fmt.Errorf("%w: %s", registry.ErrLocalRepo, c.Key())
	}
	if p.maxFileBytes > 0 && f.Size > p.maxFileBytes {
		return nil, errFileTooLarge{repo: c.Key(), path: f.Path, size: f.Size, limit: p.maxFileBytes}
	}
	job := newJob[struct{}]()
	job.progress = &mirror.Progress{}
	if p.maxTotalBytes > 0 {
		if err := p.count(ctx); err != nil {
			return nil, err
		}
		job.admit = func() error { return p.admitFetch(f) }
		job.release = func() { p.reserved -= f.Size }
	}
	job.origin, job.via = jobIDs(ctx), mirror.Via(ctx)
	job.started = p.m.fetchesStarted
	job.finished = func(err error) { p.m.fetches.With(pullOutcome(err, false)).Inc() }
	if p.stream {
		job.tail = blob.NewTail()
		job.ended = func(ctx context.Context, err error) {
			// The tail ends first, so no unverified byte is handed out after
			// this; then the file is distrusted, before anyone waiting on the
			// job, or a request that comes after it, is answered.
			if job.tail.End() && err != nil {
				p.distrust(ctx, c, f, err)
			}
		}
	}
	return joinJob(ctx, p, p.fileJobs, p.slots, jobKey(ctx, c.Key()+"@"+c.SHA+":"+f.Path), job, func(ctx context.Context) (struct{}, error) {
		started := time.Now() // a duration is real time, not the server's clock
		downloaded, err := mirror.FetchFileWatched(ctx, p.upstreams, p.reg, c, f, job.tail, job.progress)
		if err != nil {
			p.log.WarnContext(ctx, "pull-through could not fetch a file", "repo", c.Key(), "sha", c.SHA, "path", f.Path, "error", err)
			return struct{}{}, err
		}
		if downloaded {
			p.m.fetchedBytes.Add(f.Size)
			p.mu.Lock()
			p.fetchedSince += f.Size
			p.mu.Unlock()
		}
		p.log.InfoContext(ctx, "pull-through fetched a file", "repo", c.Key(), "sha", c.SHA, "path", f.Path, "bytes", f.Size,
			"took", time.Since(started).Round(time.Millisecond))
		return struct{}{}, nil
	})
}

// count makes sure what admitFetch reckons the registry stores was counted
// from the database no longer than catalogueTTL ago, counting it again
// otherwise. That is one statement over the blobs table, at most once per
// catalogueTTL however many requests arrive, never one per request.
//
// The bytes fetched while the count runs may be counted twice until the
// next count, never left out: the reckoning errs toward refusing early.
// Bytes stored by a push or a mirror, and bytes freed by gc or a delete,
// are seen at the next count.
func (p *puller) count(ctx context.Context) error {
	p.countMu.Lock()
	defer p.countMu.Unlock()
	now := p.now()
	p.mu.Lock()
	fresh := !p.countedAt.IsZero() && now.Sub(p.countedAt) < catalogueTTL && !now.Before(p.countedAt)
	before := p.fetchedSince
	p.mu.Unlock()
	if fresh {
		return nil
	}
	_, stored, err := p.reg.BlobTotals(ctx)
	if err != nil {
		return fmt.Errorf("count what the registry stores: %w", err)
	}
	p.mu.Lock()
	p.counted, p.countedAt = stored, now
	p.fetchedSince -= before
	p.mu.Unlock()
	return nil
}

// admitFetch decides, under the coordinator's lock, whether a new fetch of
// f may start under maxTotalBytes, and if so reserves its size until the
// fetch is over. What counts is every blob the registry stores, however it
// came (upload, mirror, pull-through), plus what fetches under way will
// add. Only fetching on demand is refused; uploads and mirrors are not, and
// neither is serving what is stored.
func (p *puller) admitFetch(f registry.File) error {
	if p.counted+p.fetchedSince+p.reserved+f.Size > p.maxTotalBytes {
		p.m.refusedFull.Inc()
		return errRegistryFull{path: f.Path, size: f.Size, limit: p.maxTotalBytes}
	}
	p.reserved += f.Size
	return nil
}

// distrust records that bytes of f were sent to a client while it was being
// fetched and were then never verified, because the fetch failed with err.
// Some client may be holding those bytes as the start of the file, and the
// registry cannot tell which. So from here until the server stops, f's
// content (named by its ETag, wherever it is listed) is treated two ways
// differently (stream.go):
//
//   - it is not sent while being fetched again: the next fetch is verified
//     and stored first, and a failure is answered with a status;
//   - a request for part of it is answered with all of it, so that a client
//     resuming a download replaces what it has and does not add to it.
//
// The set is bounded. If it ever fills, every file is treated that way,
// which costs resumed downloads their saving and never their correctness.
func (p *puller) distrust(ctx context.Context, c registry.Commit, f registry.File, err error) {
	p.mu.Lock()
	full := len(p.distrusted) >= maxDistrusted
	if full {
		p.distrustAll = true
	} else {
		p.distrusted[f.ETag()] = struct{}{}
	}
	p.mu.Unlock()
	p.log.WarnContext(ctx, "pull-through sent part of a file to clients before its fetch failed; until the registry restarts this file is verified before it is sent, and a request for part of it is answered with the whole",
		"repo", c.Key(), "sha", c.SHA, "path", f.Path, "error", err)
	if full {
		p.log.ErrorContext(ctx, "so many streamed fetches have failed that the registry now answers every request for part of a file with the whole file, until it restarts", "limit", maxDistrusted)
	}
}

// distrusts reports whether bytes of the file with this ETag were sent
// unverified and never vouched for (see distrust).
func (p *puller) distrusts(etag string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, listed := p.distrusted[etag]
	return listed || p.distrustAll
}

// pullCause is the cause (classify) of the error a pull-through job ended
// with: a listing's, or a file's. The job runs on the registry's own
// initiative (cause.ownWork). And what "not found" means differs by what
// was fetched. For a listing it is an answer: the upstream does not have
// the revision, or it belongs in a repository created here, which
// pull-through does not add to; the local "not found" then stands. For a
// file the upstream listed, it is the upstream's failure.
func pullCause(err error, listing bool) cause {
	c := classify(err)
	switch {
	case listing && c == causeRequest && errors.Is(err, registry.ErrLocalRepo):
		return causeNotFound
	case !listing && c == causeNotFound:
		return causeUpstream
	}
	return c.ownWork()
}

// pullFailure is the error a client is answered with for a pull-through
// job's failure, marked by its cause (pullCause): only what the upstream
// caused is reported as the upstream's (502, with the reason), and a
// failure of the registry's own is 500, logged in full, and described to
// the client no further.
func pullFailure(err error, listing bool) error {
	switch pullCause(err, listing) {
	case causeUpstream, causeVerification:
		return errUpstream{err}
	case causeLocal:
		return errInternal{err}
	}
	return err
}

// resolve is Registry.Resolve with pull-through: a revision the registry
// does not hold is recorded from upstream first, when that is enabled and
// the repository is allowed.
//
// Only two kinds of repository are ever looked up upstream: one the
// registry does not hold at all, and one that itself came from the upstream
// (by mirroring or pull-through, so its upstream field is set). A
// repository created here by a push or an upload is never added to from
// upstream: whoever holds the same name on the hub must not be able to put
// revisions into it.
func (s *Server) resolve(ctx context.Context, repo, rev string) (registry.Commit, error) {
	c, err := s.reg.Resolve(ctx, repo, rev)
	if err == nil || s.puller == nil || cameBack(ctx) {
		// A request that has come back to this registry is answered from
		// what it holds (loop.go).
		return c, err
	}
	switch {
	case errors.Is(err, registry.ErrRepoNotFound):
		// Not held at all. The allow list decides, below.
	case errors.Is(err, registry.ErrRevisionNotFound):
		held, repoErr := s.reg.GetRepo(ctx, repo)
		if repoErr != nil || held.Upstream == "" {
			return c, err
		}
	default:
		return c, err
	}
	// Nothing is sent upstream that the registry itself would not accept
	// as a name.
	if registry.ValidateRepoKey(repo) != nil || !validRevision(rev) || !s.puller.allowed(repo) {
		return c, err
	}
	stored, pullErr := s.puller.ensure(ctx, repo, rev)
	switch pullCause(pullErr, true) {
	case causeNone:
		return s.reg.Resolve(ctx, stored, rev)
	case causeNotFound:
		// Upstream does not have it either, or it belongs in a repository
		// that was created here: the local "not found" stands.
		return c, err
	}
	return c, pullFailure(pullErr, true)
}

// validRevision reports whether rev could name a revision: a full revision
// id, or a branch or tag name the registry would accept.
func validRevision(rev string) bool {
	return registry.IsSHA(rev) || registry.ValidateRefName(rev) == nil
}
