// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

// Package server is the HTTP face of the registry. It serves three things
// from one handler: the Hugging Face compatible routes existing clients
// call (hf.go, hfupload.go), the registry's own REST API (api.go,
// backup.go) and the web UI (ui.go).
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/model-delivery/registry/internal/blob"
	"github.com/model-delivery/registry/internal/kit"
	"github.com/model-delivery/registry/internal/mirror"
	"github.com/model-delivery/registry/internal/registry"
)

// Config is everything the handler needs besides the registry.
type Config struct {
	// AnonymousRead lets requests without a token browse and download.
	// Writes always need a token.
	AnonymousRead bool
	// Upstream is the hub mirrored from. It is fixed by the operator and
	// never taken from a request, so the server cannot be pointed at
	// arbitrary hosts.
	Upstream      string
	UpstreamToken string
	// Upstreams, when not empty, is the hubs mirrored from, in the order
	// they are tried (mirror.Upstreams has the rules), each with its own
	// token, and Upstream and UpstreamToken are not used. Like Upstream it
	// comes from the operator, never from a request. New panics if it is
	// not a list mirror.NewUpstreams accepts; check it with that first.
	Upstreams []UpstreamConfig
	// RedirectDownloads answers file requests with a redirect to a signed
	// URL on the object store instead of streaming the bytes through the
	// registry. It only has an effect when the storage backend can sign
	// URLs, and clients must be able to reach the object store directly.
	RedirectDownloads bool
	// PullThrough fetches a revision from the upstream the first time a
	// client asks for one the registry does not hold, then serves it.
	PullThrough bool
	// PullThroughAllow limits pull-through to repositories matching one of
	// these globs over the whole id ("meta-llama/*"). Empty allows all.
	PullThroughAllow []string
	// PullThroughMaxFileBytes is the largest file pull-through fetches on
	// demand. A larger one is refused with an error naming `modelctl
	// mirror`. 0 means no limit.
	PullThroughMaxFileBytes int64
	// PullThroughMaxTotalBytes bounds what the registry stores, as far as
	// pull-through goes: a file fetch that would take the bytes of every
	// stored blob past it is refused with 507, and what is stored is still
	// served. Uploads and mirrors are not refused. 0 means no bound.
	PullThroughMaxTotalBytes int64
	// PullThroughConcurrency is how many files pull-through and syncs
	// together fetch from the upstream at once. Anonymous requests may start
	// fetches in all of them but one (slotPool). 0 means the default, 4.
	PullThroughConcurrency int
	// PullThroughTimeout is the most time one pull-through fetch may take
	// once it has a slot. 0 means the default, 12 hours.
	PullThroughTimeout time.Duration
	// PullThroughTicks, when set, drives the check for fetches that have
	// stalled with no one waiting for them, in place of a ticker the server
	// makes: on each value the check runs, by the clock Now. Tests send the
	// ticks themselves.
	PullThroughTicks <-chan time.Time
	// PullThroughNoStream turns off sending a file to clients while
	// pull-through is still fetching it (stream.go). With it set, nothing
	// of a file is sent until all of it is stored and verified, and the
	// first download of a large file waits for the whole fetch.
	PullThroughNoStream bool
	// MaxBlobBytes is the largest single file an upload may store, through
	// the registry API or the Hugging Face upload routes. 0 means no limit.
	// It does not apply to files mirrored or pulled through from upstream.
	MaxBlobBytes int64
	// MaxCommitBytes bounds the whole body of a Hugging Face commit request,
	// which carries the small files of an upload. 0 means the default (see
	// limits.go).
	MaxCommitBytes int64
	// BodyTimeout is how long a client may take to send the body of a small
	// JSON or form request. 0 means the default. File transfers have no
	// time limit.
	BodyTimeout time.Duration
	// BackupKeep is how many stored metadata backups to keep when one is
	// taken through the API; 0 keeps them all.
	BackupKeep int
	// SyncInterval is how often each followed repository is checked
	// against its upstream (sync.go). 0 turns the schedule off; checks then
	// run only when asked for.
	SyncInterval time.Duration
	// SyncTicks, when set, drives the schedule in place of a ticker the
	// server makes: on each value the schedule looks for repositories that
	// are due, by the clock Now. Tests send the ticks themselves. It has an
	// effect only with SyncInterval set.
	SyncTicks <-chan time.Time
	// UpstreamClient overrides the HTTP client used to reach the upstream.
	// The default one refuses redirects that lead to local and private
	// addresses; see mirror.Upstream.Client before replacing it.
	UpstreamClient *http.Client
	// AccessLog writes one line for each request when it has been answered
	// (logging.go). Off, only what a request does is logged, as before.
	AccessLog bool
	// Now is the clock the server reads; nil means time.Now. Tests set it
	// to move time: when a signed upload URL expires, how long an upstream
	// "not found" is remembered.
	Now     func() time.Time
	Version string
	Logger  *slog.Logger
}

// UpstreamConfig is one upstream: its address, the token sent to that
// address and nowhere else, and its scope (mirror.Upstream.Scope): the
// patterns of the repositories it is asked about, or none.
type UpstreamConfig struct {
	URL   string
	Token string
	Scope []string
}

// Server is the registry's HTTP handler, together with the work it does on
// its own account: pull-through fetches, which outlive the requests that
// start them. Call Shutdown before closing the registry.
type Server struct {
	reg    *registry.Registry
	cfg    Config
	log    *slog.Logger
	puller *puller // nil unless pull-through caching is on
	// instance names this registry, for as long as it runs, in the chain of
	// registries a request to an upstream has passed through (loop.go).
	instance string
	// upstreams is the configured upstreams, in order, with what is
	// remembered about each for as long as the server runs.
	upstreams *mirror.Upstreams
	// syncer checks followed repositories against their upstream, on the
	// schedule and when asked (sync.go).
	syncer  *syncer
	handler http.Handler
	// patterns is every route registered, as the mux was given it. The
	// documents that list routes are checked against it
	// (TestAPIDocumentMatchesTheRoutes).
	patterns []string
	// stop ends the server's lifetime context, which every pull-through job
	// runs on.
	stop context.CancelFunc
	// uploadKey signs the URLs large files are uploaded to. It is made at
	// start and never stored, so a restart invalidates URLs in flight; the
	// client then asks for new ones.
	uploadKey []byte
	// m is what GET /metrics reports (metrics.go). Its zero value counts
	// nothing.
	m serverMetrics
}

// New builds the server. The result is the http.Handler to serve.
func New(reg *registry.Registry, cfg Config) *Server {
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	// Lines logged with a request's or a job's context carry its ids
	// (logging.go).
	cfg.Logger = withContextIDs(cfg.Logger)
	if cfg.Upstream == "" {
		cfg.Upstream = mirror.DefaultEndpoint
	}
	if len(cfg.Upstreams) == 0 {
		cfg.Upstreams = []UpstreamConfig{{URL: cfg.Upstream, Token: cfg.UpstreamToken}}
	}
	// The server's lifetime: from here until Shutdown. Background work is
	// started on it, never on a request's context and never on none.
	lifetime, stop := context.WithCancel(context.Background())
	s := &Server{reg: reg, cfg: cfg, log: cfg.Logger, stop: stop, uploadKey: newUploadKey(), instance: newID(8)}
	s.m.declare(cfg.Version, s.now())
	s.upstreams = s.newUpstreams()
	s.warnOutOfScope(lifetime)
	// Pull-through fetches and syncs take turns at the same upstream slots,
	// so that together they never ask more of the upstream than the limits.
	concurrency := cfg.PullThroughConcurrency
	if concurrency <= 0 {
		concurrency = defaultPullConcurrency
	}
	slots := newUpstreamSlots(concurrency)
	if cfg.PullThrough {
		s.puller = newPuller(reg, s.upstreams, cfg.PullThroughAllow, cfg.PullThroughMaxFileBytes, cfg.Logger)
		s.puller.ctx, s.puller.now = lifetime, s.now
		s.puller.stream = !cfg.PullThroughNoStream
		s.puller.maxTotalBytes = cfg.PullThroughMaxTotalBytes
		if cfg.PullThroughTimeout > 0 {
			s.puller.timeout = cfg.PullThroughTimeout
		}
		s.puller.m = s.m.pull
		s.puller.slots, s.puller.listings = slots.files, slots.listings
		ticks, stopTicker := cfg.PullThroughTicks, func() {}
		if ticks == nil {
			ticker := time.NewTicker(stallCheckPeriod)
			ticks, stopTicker = ticker.C, ticker.Stop
		}
		s.puller.watch(ticks, stopTicker)
	}
	s.syncer = newSyncer(s, lifetime, cfg.SyncInterval, slots)
	if cfg.SyncInterval > 0 {
		ticks, stopTicker := cfg.SyncTicks, func() {}
		if ticks == nil {
			ticker := time.NewTicker(min(syncTickPeriod, cfg.SyncInterval))
			ticks, stopTicker = ticker.C, ticker.Stop
		}
		s.syncer.schedule(ticks, stopTicker)
	}

	// Every route is registered with the access it needs: gate, with a role
	// and the way a refusal is written, or public, with a comment saying why
	// no role is asked for. Handlers do not check roles themselves.
	mux := http.NewServeMux()
	handle := func(pattern string, h http.Handler) {
		s.patterns = append(s.patterns, pattern)
		mux.Handle(pattern, h)
	}
	// Says only that the process is up; probes carry no token.
	handle("GET /healthz", public(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "version": cfg.Version})
	}))
	// What the registry is doing, for Prometheus (metrics.go). It follows
	// read access, as browsing does: counts of what is stored say how much
	// a private registry holds. A scraper sends a token as a bearer token.
	handle("GET /metrics", s.gate(registry.RoleRead, asAPI, s.serveMetrics))

	// Registry API. Models live under /api/v1/repos, as they always have,
	// and datasets under /api/v1/datasets: the same routes and the same
	// handlers, given the type.
	api := func(minimum registry.Role, h http.HandlerFunc) http.Handler { return s.gate(minimum, asAPI, h) }
	for _, typ := range []registry.RepoType{registry.TypeModel, registry.TypeDataset} {
		root := apiRepoRoot(typ)
		handle("GET "+root, api(registry.RoleRead, s.apiListRepos(typ)))
		handle("GET "+root+"/{ns}/{name}", api(registry.RoleRead, s.apiGetRepo(typ)))
		handle("GET "+root+"/{ns}/{name}/revisions/{rev...}", api(registry.RoleRead, s.apiGetRevision(typ)))
		handle("POST "+root+"/{ns}/{name}/commits", api(registry.RoleWrite, s.apiCommit(typ)))
		handle("DELETE "+root+"/{ns}/{name}", api(registry.RoleAdmin, s.apiDeleteRepo(typ)))
		handle("POST "+root+"/{ns}/{name}/follow", api(registry.RoleWrite, s.apiFollow(typ)))
		handle("DELETE "+root+"/{ns}/{name}/follow", api(registry.RoleWrite, s.apiUnfollow(typ)))
		handle("POST "+root+"/{ns}/{name}/sync", api(registry.RoleWrite, s.apiSyncNow(typ)))
	}
	handle("GET /api/v1/follows", api(registry.RoleRead, s.apiListFollows))
	handle("POST /api/v1/sync", api(registry.RoleWrite, s.apiSyncAll))
	handle("HEAD /api/v1/blobs/{sha256}", api(registry.RoleWrite, s.apiStatBlob))
	handle("PUT /api/v1/blobs/{sha256}", api(registry.RoleWrite, s.apiPutBlob))
	handle("POST /api/v1/mirror", api(registry.RoleWrite, s.apiMirror(false)))
	// Admin: it changes which upstream a repository's branches, tags and
	// listings come from from then on, every sync included, which the
	// write role, that can mirror and push, cannot do.
	handle("POST /api/v1/mirror/rebind", api(registry.RoleAdmin, s.apiMirror(true)))
	handle("GET /api/v1/stats", api(registry.RoleRead, s.apiStats))
	// Admin: it names the configured upstreams, which can be internal
	// hosts, and how each is failing, which is the operator's business.
	// The metrics give each one's health by position at read.
	handle("GET /api/v1/upstreams", api(registry.RoleAdmin, s.apiUpstreams))
	handle("POST /api/v1/gc", api(registry.RoleAdmin, s.apiGC))
	handle("POST /api/v1/verify", api(registry.RoleAdmin, s.apiVerify))
	handle("GET /api/v1/backups", api(registry.RoleAdmin, s.apiListBackups))
	handle("POST /api/v1/backups", api(registry.RoleAdmin, s.apiBackupNow))
	handle("GET /api/v1/backups/snapshot", api(registry.RoleAdmin, s.apiSnapshot))
	// The address v0.3.0 shipped, kept so its clients go on working.
	handle("GET /api/v1/backup/snapshot", api(registry.RoleAdmin, s.apiSnapshot))
	handle("GET /api/v1/tokens", api(registry.RoleAdmin, s.apiListTokens))
	handle("POST /api/v1/tokens", api(registry.RoleAdmin, s.apiCreateToken))
	handle("DELETE /api/v1/tokens/{name}", api(registry.RoleAdmin, s.apiRevokeToken))

	// Hugging Face compatible routes. Their paths carry percent-encoded
	// revisions and repository ids of two segments, so they are parsed by
	// hand instead of by mux patterns: hfRepos does that for everything
	// under /api/models/ and /api/datasets/ and gates each route it finds
	// with its own role. Spaces fall through to the "not implemented" below.
	handle(hfModelsRoot, public(s.hfRepos))
	handle(hfDatasetsRoot, public(s.hfRepos))
	// Answers who a token is, so it authenticates by itself: 401 unless the
	// request carries a token this registry issued. No role is needed to
	// ask, and an open registry's anonymous read does not apply.
	handle("GET /api/whoami-v2", public(s.hfWhoami))
	// Uploads from Hugging Face clients (hfupload.go).
	handle("POST /api/repos/create", s.gate(registry.RoleWrite, asHF, s.hfCreateRepo))
	handle("POST /api/validate-yaml", s.gate(registry.RoleRead, asHF, s.hfValidateYAML))
	// Opened by the signed URL the batch route issued and by nothing else:
	// clients send the file here without their token, as they would to a
	// hub's object store. hfLFSUpload checks the signature, its expiry and
	// that the token it was issued to still has the write role.
	handle("PUT /api/lfs/upload/{sha256}", public(s.hfLFSUpload))
	// A fixed explanation and a fixed "not implemented": neither says
	// anything about what the registry holds.
	handle("/api/xet-is-not-supported/", public(func(w http.ResponseWriter, _ *http.Request) {
		hfError(w, http.StatusBadRequest, xetHint)
	}))
	handle("/api/", public(func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "this endpoint is not implemented by the registry")
	}))

	// Web UI.
	// The stylesheet and icon, which the sign-in page needs too.
	handle("GET /static/", public(http.StripPrefix("/static/", http.FileServerFS(staticFS())).ServeHTTP))
	// Signing in and out have to work without a token; signing in grants
	// nothing unless the token typed into the form is valid.
	handle("GET /ui/login", public(s.uiLoginForm))
	handle("POST /ui/login", public(s.uiLogin))
	handle("POST /ui/logout", public(s.uiLogout))
	for _, typ := range []registry.RepoType{registry.TypeModel, registry.TypeDataset} {
		page := uiRepoRoot(typ)
		handle("GET "+page+"{ns}/{name}", s.gate(registry.RoleRead, asUI, s.uiRepo(typ)))
		handle("POST "+page+"{ns}/{name}/delete", s.gate(registry.RoleAdmin, asUI, s.uiDeleteRepo(typ)))
	}

	// Everything else: file downloads at /{ns}/{name}/resolve/{rev}/{path}
	// and /datasets/{ns}/{name}/resolve/..., the large-file batch, the UI
	// home page and hub-style repository links. Like hfRepos, root parses
	// the path and gates what it finds.
	handle("/", public(s.root))

	// Browsers may only make state-changing requests from our own pages.
	// Non-browser clients (the CLI, Python libraries) are unaffected.
	// Outermost, every request is counted (metrics.go), whatever becomes of it.
	s.handler = s.instrument(s.guardBodies(http.NewCrossOriginProtection().Handler(s.identify(mux))))
	return s
}

// ServeHTTP makes the server the handler to pass to http.Server.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.handler.ServeHTTP(w, r) }

// Shutdown ends the work the server does on its own account and waits for
// it: pull-through fetches, syncs and the sync schedule are cancelled, and
// Shutdown returns once every one of them has stopped, or with ctx's error
// if they have not by then. Requests are not its business; stop the
// http.Server for those.
//
// Call it before closing the registry. After it returns nil, nothing the
// server started is still reading or writing.
func (s *Server) Shutdown(ctx context.Context) error {
	s.stop()
	var errs []error
	if s.puller != nil {
		errs = append(errs, s.puller.wait(ctx))
	}
	errs = append(errs, s.syncer.wait(ctx))
	return errors.Join(errs...)
}

// The defaults of PullThroughConcurrency and PullThroughTimeout, for the
// command line to show.
const (
	DefaultPullThroughConcurrency = defaultPullConcurrency
	DefaultPullThroughTimeout     = defaultPullTimeout
)

// upstreamSlots are the turns at the upstream that the server's own work
// takes: file fetches, and listings, which have slots of their own so that
// they never wait behind a file. Pull-through jobs hold a slot for their
// whole run; a sync holds one per file or listing (sync.go).
type upstreamSlots struct {
	files, listings *slotPool
	// file and listing take one of each for a sync, for internal/mirror.
	file, listing mirror.Slot
}

// newUpstreamSlots makes the pools: files file slots, the setting
// --pull-through-concurrency, and the listings' own.
func newUpstreamSlots(files int) upstreamSlots {
	s := upstreamSlots{files: newSlotPool(files), listings: newSlotPool(maxConcurrentListings)}
	s.file, s.listing = s.files.vouchedSlot(), s.listings.vouchedSlot()
	return s
}

// slotPool is a number of turns at the upstream, shared by work that is
// vouched for (a sync, which an operator set up, and a fetch that a request
// with a token asked for) and work that is not (a fetch only anonymous
// requests asked for). Work that is not vouched for may hold all slots but
// one, so that however many anonymous requests start fetches, a sync or an
// authenticated request finds a slot it can take: at worst it waits for
// other vouched work, never behind a queue of anonymous fetches. A pool of
// one slot keeps none back.
//
// Whoever waits is woken whenever a slot is given back, and the first to
// look takes it; there is no queue order.
type slotPool struct {
	mu   sync.Mutex
	size int
	held int // slots taken
	open int // of those, taken by work not vouched for
	// freed is closed, and replaced, when a slot is given back or a waiter
	// becomes vouched for (nudge).
	freed chan struct{}
}

func newSlotPool(size int) *slotPool {
	return &slotPool{size: max(size, 1), freed: make(chan struct{})}
}

// take waits for a slot as long as ctx lives. vouched says whether the work
// is vouched for; it is asked again each time a slot is free, under the
// pool's lock, so work that becomes vouched for while it waits is let in.
func (p *slotPool) take(ctx context.Context, vouched func() bool) (release func(), err error) {
	for {
		p.mu.Lock()
		v := vouched()
		if p.held < p.size && (v || p.open < max(1, p.size-1)) {
			p.held++
			if !v {
				p.open++
			}
			p.mu.Unlock()
			var once sync.Once
			return func() { once.Do(func() { p.give(v) }) }, nil
		}
		freed := p.freed
		p.mu.Unlock()
		select {
		case <-freed:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// give returns a slot taken with vouched as it was.
func (p *slotPool) give(vouched bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.held--
	if !vouched {
		p.open--
	}
	p.wake()
}

// nudge has every waiter look again, after one of them became vouched for.
func (p *slotPool) nudge() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.wake()
}

// wake releases every waiter; the caller holds p.mu.
func (p *slotPool) wake() {
	close(p.freed)
	p.freed = make(chan struct{})
}

// inUse is how many slots are taken now, and how many of them by work not
// vouched for.
func (p *slotPool) inUse() (held, open int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.held, p.open
}

// vouchedSlot takes slots for work that is always vouched for: a sync's.
func (p *slotPool) vouchedSlot() mirror.Slot {
	return func(ctx context.Context) (func(), error) {
		return p.take(ctx, func() bool { return true })
	}
}

// vouchedFor reports whether the request whose context this is presented a
// token the registry knows, of any role.
func vouchedFor(ctx context.Context) bool {
	tok, _ := ctx.Value(identityKey{}).(registry.Token)
	return tok.Role != ""
}

// now is the server's clock. Deadlines set on a connection are the one use
// of time that does not go through it: those are the operating system's.
func (s *Server) now() time.Time {
	if s.cfg.Now != nil {
		return s.cfg.Now()
	}
	return time.Now()
}

// root routes what no mux pattern claims. It checks nothing itself: each
// route below is gated with its own role where it is chosen.
func (s *Server) root(w http.ResponseWriter, r *http.Request) {
	segs, ok := splitPath(r.URL.EscapedPath())
	if !ok {
		writeError(w, http.StatusBadRequest, "malformed path")
		return
	}
	read := r.Method == http.MethodGet || r.Method == http.MethodHead
	to := parseRootPath(segs)
	switch {
	case to.kind == rootHome && !read, to.kind == rootLFSBatch && r.Method != http.MethodPost:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	case to.kind == rootHome:
		s.gate(registry.RoleRead, asUI, s.uiIndex).ServeHTTP(w, r)
	case to.kind == rootLFSBatch:
		s.gate(registry.RoleWrite, asHF, func(w http.ResponseWriter, r *http.Request) { s.hfLFSBatch(w, r, to.key()) }).ServeHTTP(w, r)
	case to.kind == rootResolve:
		rev, file := to.rest[0], strings.Join(to.rest[1:], "/")
		s.gate(registry.RoleRead, asHF, func(w http.ResponseWriter, r *http.Request) { s.hfResolve(w, r, to.key(), rev, file) }).ServeHTTP(w, r)
	case to.kind == rootRepoLink && r.Method == http.MethodGet:
		// A hub-style link. It only points at the repository page, which is
		// gated, and says nothing about whether the repository exists.
		http.Redirect(w, r, uiRepoRoot(to.typ)+url.PathEscape(to.ns)+"/"+url.PathEscape(to.name), http.StatusFound) // each segment may itself hold an encoded slash
	default:
		http.NotFound(w, r)
	}
}

// rootKind is which of root's routes a path is.
type rootKind int

const (
	rootOther    rootKind = iota // none: not found
	rootHome                     // the web UI's home page, /
	rootResolve                  // a file: {repo}/resolve/{rev}/{path...}
	rootLFSBatch                 // the large-file batch: {repo}.git/info/lfs/objects/batch
	rootRepoLink                 // a hub-style link to a repository: {repo}
)

// rootPath is what a path that no mux pattern claims addresses. root and
// routeClass both read paths through parseRootPath, so that what is counted
// is what is served.
type rootPath struct {
	kind     rootKind
	typ      registry.RepoType
	ns, name string
	// rest is what follows "resolve": the revision, then the file's path.
	rest []string
}

// key is the addressed repository's key.
func (p rootPath) key() string { return registry.RepoKey(p.typ, p.ns+"/"+p.name) }

// parseRootPath reads decoded path segments the way the Hub lays out its
// addresses: a model at /{ns}/{name}/..., and a dataset at
// /datasets/{ns}/{name}/.... A model whose namespace is literally
// "datasets", recorded before that namespace was reserved, is still reached
// at its own addresses, except where the path also reads as a dataset's.
func parseRootPath(segs []string) rootPath {
	if len(segs) == 0 {
		return rootPath{kind: rootHome}
	}
	if segs[0] == kit.DatasetsSegment && len(segs) >= 3 {
		if p := parseRepoPath(registry.TypeDataset, segs[1:]); p.kind != rootOther {
			return p
		}
	}
	return parseRepoPath(registry.TypeModel, segs)
}

// parseRepoPath reads segs, which begin with a repository's namespace and
// name, as one of root's routes for a repository of type typ.
func parseRepoPath(typ registry.RepoType, segs []string) rootPath {
	switch {
	case len(segs) == 6 && strings.HasSuffix(segs[1], ".git") && strings.Join(segs[2:], "/") == "info/lfs/objects/batch":
		return rootPath{kind: rootLFSBatch, typ: typ, ns: segs[0], name: strings.TrimSuffix(segs[1], ".git")}
	case len(segs) >= 5 && segs[2] == "resolve":
		return rootPath{kind: rootResolve, typ: typ, ns: segs[0], name: segs[1], rest: segs[3:]}
	case len(segs) == 2:
		return rootPath{kind: rootRepoLink, typ: typ, ns: segs[0], name: segs[1]}
	}
	return rootPath{}
}

// splitPath splits an escaped URL path into decoded segments, so an
// encoded slash inside a segment (a revision like refs%2Fpr%2F1) survives.
func splitPath(escaped string) ([]string, bool) {
	trimmed := strings.Trim(escaped, "/")
	if trimmed == "" {
		return nil, true
	}
	parts := strings.Split(trimmed, "/")
	for i, p := range parts {
		dec, err := url.PathUnescape(p)
		if err != nil || dec == "" {
			return nil, false
		}
		parts[i] = dec
	}
	return parts, true
}

// newUpstreams makes the list of upstreams the configuration names, on
// the server's clock, counted in its metrics.
func (s *Server) newUpstreams() *mirror.Upstreams {
	list := make([]*mirror.Upstream, len(s.cfg.Upstreams))
	for i, u := range s.cfg.Upstreams {
		list[i] = &mirror.Upstream{Endpoint: u.URL, Token: u.Token, Scope: u.Scope, Client: s.cfg.UpstreamClient, Instance: s.instance, Log: s.log}
	}
	set, err := mirror.NewUpstreams(list, s.now, &s.m.upstream)
	if err != nil {
		panic(fmt.Sprintf("server: the upstreams are not a list the registry can use: %v", err))
	}
	s.m.declareUpstreams(set.Len())
	// Each repository the registry holds from an upstream is asked of that
	// upstream for its names (mirror's route.go), as the registry records it.
	return set.WithRegistry(s.reg)
}

// outOfScopeShown is how many repositories the start-up warning about
// scopes names; it says how many more there are.
const outOfScopeShown = 5

// warnOutOfScope logs, once at start, the repositories that come from an
// upstream whose scope does not match them. Nothing about their names
// changes until each is moved with modelctl mirror --rebind or the scope is
// changed; the registry starts all the same, so that it goes on serving
// what it holds.
func (s *Server) warnOutOfScope(ctx context.Context) {
	if !slices.ContainsFunc(s.cfg.Upstreams, func(u UpstreamConfig) bool { return len(u.Scope) > 0 }) {
		return
	}
	repos, err := s.reg.ListRepos(ctx)
	if err != nil {
		s.log.ErrorContext(ctx, "could not check the repositories against the upstreams' scopes", "error", err)
		return
	}
	var names []string
	for _, r := range repos {
		if _, state := s.upstreams.Binding(r.Key(), r.Upstream); state == mirror.BindingOutOfScope {
			names = append(names, r.Key())
		}
	}
	if len(names) == 0 {
		return
	}
	shown := names[:min(len(names), outOfScopeShown)]
	s.log.WarnContext(ctx, "repositories come from an upstream whose scope does not cover them; nothing is asked about their branches, tags or listings until each is moved with modelctl mirror --rebind, or the scope is changed",
		"count", len(names), "repos", strings.Join(shown, ","), "more", len(names)-len(shown))
}

// rebound logs that a mirror or a sync bound a repository to another
// upstream than the one it was recorded from.
func (s *Server) rebound(ctx context.Context, b mirror.Rebinding) {
	s.log.InfoContext(ctx, "repository now comes from another upstream", "repo", b.Repo, "from", kit.RedactPasswords(b.From), "to", kit.RedactPasswords(b.To))
}

// isHTTPS reports whether the client reached the server over HTTPS, either
// directly or through a proxy that says so.
func isHTTPS(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

// baseURL is how the client reached this server, for links sent back to it.
func baseURL(r *http.Request) string {
	if isHTTPS(r) {
		return "https://" + r.Host
	}
	return "http://" + r.Host
}

// ---- authentication ----

const cookieName = "md_token"

// presentedToken returns the secret a request carries, if any.
func presentedToken(r *http.Request) string {
	const scheme = "bearer "
	if h := r.Header.Get("Authorization"); len(h) > len(scheme) && strings.EqualFold(h[:len(scheme)], scheme) {
		return strings.TrimSpace(h[len(scheme):])
	}
	if c, err := r.Cookie(cookieName); err == nil {
		return c.Value
	}
	return ""
}

// identityKey is the request context key under which identify leaves the
// token a request presented.
type identityKey struct{}

// identify looks up the token a request carries, once, before any handler
// runs, and leaves the answer in the request's context for identity.
//
// "No such token" and "the database could not be asked" are different
// answers. The first is an anonymous request. The second is the server's
// failure: it is logged and answered 500, not passed off as a 401 that
// tells every user their token is bad.
func (s *Server) identify(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok, _, err := s.reg.Authenticate(r.Context(), presentedToken(r))
		if err != nil {
			s.fail(w, r, fmt.Errorf("look up the request's access token: %w", err))
			return
		}
		noteTokenName(r.Context(), tok.Name)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), identityKey{}, tok)))
	})
}

// identity is the token the request presented; the zero Token, which has
// no role, when it presented none this registry knows. A token from
// elsewhere grants nothing: people who switch HF_ENDPOINT often still send
// their Hugging Face token, and that must not break anonymous reads.
func (s *Server) identity(r *http.Request) registry.Token {
	tok, identified := r.Context().Value(identityKey{}).(registry.Token)
	if !identified {
		// A handler reached without identify in front of it, which only a
		// test does. A lookup that fails here grants nothing.
		var err error
		if tok, _, err = s.reg.Authenticate(r.Context(), presentedToken(r)); err != nil {
			s.log.ErrorContext(r.Context(), "look up the request's access token", "error", err)
			return registry.Token{}
		}
	}
	return tok
}

// errorStyle is how a route tells a caller it may not do what it asked.
type errorStyle int

const (
	// asAPI answers 401 or 403 with the registry API's JSON error.
	asAPI errorStyle = iota
	// asHF answers the same statuses and repeats the message in
	// X-Error-Message, which is where Hugging Face clients read it.
	asHF
	// asUI answers a browser: a visitor who may not read is sent to the
	// sign-in page, and one who may read but not do what was asked is shown
	// that page with the reason.
	asUI
)

// gate is the one place access is decided. It lets a request through to h
// when its token has at least the minimum role, or when the role is read
// and the registry is open to anonymous readers; otherwise it answers in
// the given style and h never runs.
func (s *Server) gate(minimum registry.Role, style errorStyle, h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		held := s.identity(r).Role
		if held.Allows(minimum) || (minimum == registry.RoleRead && s.cfg.AnonymousRead) {
			if minimum != registry.RoleRead {
				// Only a request with a token of the role a write needs has its
				// upload's body untimed (limits.go).
				admitTransfer(w, r)
			}
			h(w, r)
			return
		}
		// Any role at all means the request carried a token of ours.
		s.refuse(w, r, minimum, style, held.Allows(registry.RoleRead))
	})
}

// public marks a route that asks for no role, so that every registration
// says how it is protected. The comment at each use says why none is asked.
func public(h http.HandlerFunc) http.Handler { return h }

// refuse answers a request the gate turned away.
func (s *Server) refuse(w http.ResponseWriter, r *http.Request, minimum registry.Role, style errorStyle, authenticated bool) {
	if style == asUI {
		if minimum == registry.RoleRead {
			http.Redirect(w, r, "/ui/login", http.StatusSeeOther)
			return
		}
		s.render(w, r, http.StatusForbidden, "login.html", "Sign in", map[string]any{
			"Error": "That needs a token with the " + string(minimum) + " role.",
		})
		return
	}
	status, msg := http.StatusForbidden, "this token does not have permission for this operation"
	if !authenticated {
		status, msg = http.StatusUnauthorized, "a valid access token is required"
		w.Header().Set("WWW-Authenticate", `Bearer realm="registry"`)
	}
	if style == asAPI {
		writeError(w, status, msg)
		return
	}
	if minimum == registry.RoleWrite {
		// The write routes Hugging Face clients call are the upload steps;
		// say what the person running the upload has to change.
		msg = "this token does not have permission to upload; it needs the write role"
		if !authenticated {
			msg = "uploading needs an access token with the write role: set HF_TOKEN"
		}
	}
	hfError(w, status, msg)
}

// ---- responses ----

// Statuses and headers with no name in net/http.
const (
	// statusClientClosedRequest is the conventional status for a request
	// whose client went away before it was answered. Nobody receives it; it
	// is what the access log of a proxy in front shows.
	statusClientClosedRequest = 499
	// retryAfterBusy is how long a client is told to wait when the registry
	// cannot take on another fetch.
	retryAfterBusy = time.Minute
	// internalErrorMessage is all a client is told about a failure of the
	// server's own. The log has the rest.
	internalErrorMessage = "internal error"
)

// The values of X-Error-Code that huggingface_hub turns into its own
// exceptions (RepositoryNotFoundError and so on).
const (
	hfCodeRepoNotFound     = "RepoNotFound"
	hfCodeRevisionNotFound = "RevisionNotFound"
	hfCodeEntryNotFound    = "EntryNotFound"
)

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// errInternal marks a failure as the server's own, whatever it wraps: it is
// answered 500 and logged in full, and the client is told only that
// something went wrong. Wrapping is for errors that would otherwise be
// classified by what is inside them.
type errInternal struct{ err error }

func (e errInternal) Error() string { return e.err.Error() }
func (e errInternal) Unwrap() error { return e.err }

// cause is whose failure an error is. classify decides it, once, and the
// rest follows from it: the status a client is answered with (statusFor),
// how much it is told (failure), the level it is logged at (level), and how
// a metric counts it (pullOutcome, syncOutcome).
type cause int

// The causes, in order of how much an operator needs to hear of them: of
// several failures joined together, the one latest in this list decides.
const (
	causeNone      cause = iota
	causeCancelled       // the client went away
	causeStopping        // the server is shutting down
	causeBusy            // too many fetches are waiting already
	causeFull            // a fetch would take what the registry stores past the operator's bound
	// causeRequest is the request's own doing: a name that is not allowed,
	// something the registry does not hold, a conflict with what it holds,
	// a size limit. requestStatus says which.
	causeRequest
	causeNotFound     // the upstream does not have what was asked for
	causeUpstream     // the upstream failed: unreachable, an error answer, an answer that is not a hub's, an address not followed
	causeVerification // the upstream sent content that did not match its digest or size
	causeLocal        // the registry's own: its disk, its database, or anything not known
)

// classify says whose failure err is. Only what mirror.FromUpstream vouches
// for (or what is marked errUpstream) is the upstream's; anything it does
// not recognise is the registry's own. Of several errors joined together
// the gravest decides, so a failure of the registry's own is never hidden
// behind an upstream's.
func classify(err error) cause {
	if err == nil {
		return causeNone
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		worst := causeNone
		for _, e := range joined.Unwrap() {
			worst = max(worst, classify(e))
		}
		if worst == causeNone {
			worst = causeLocal // a join of nothing is not a success
		}
		return worst
	}
	switch {
	case errors.As(err, new(errInternal)):
		return causeLocal
	case errors.As(err, new(errUpstream)):
		if errors.Is(err, blob.ErrMismatch) {
			return causeVerification
		}
		return causeUpstream
	case errors.Is(err, context.Canceled):
		return causeCancelled
	case errors.Is(err, errShuttingDown):
		return causeStopping
	case errors.Is(err, errPullBusy):
		return causeBusy
	case errors.As(err, new(errRegistryFull)):
		return causeFull
	case mirror.FromUpstream(err):
		switch {
		case errors.Is(err, mirror.ErrUpstreamNotFound):
			return causeNotFound
		case errors.Is(err, blob.ErrMismatch):
			return causeVerification
		}
		return causeUpstream
	}
	if status, _ := requestStatus(err); status != 0 {
		return causeRequest
	}
	return causeLocal
}

// ownWork is c for work the registry does on its own initiative (a
// pull-through job, a sync check) rather than as a request asked: there a
// failure that would be the request's is the registry's own.
func (c cause) ownWork() cause {
	if c == causeRequest {
		return causeLocal
	}
	return c
}

// level is the level a failure of this cause is logged at.
func (c cause) level() slog.Level {
	switch c {
	case causeLocal:
		return slog.LevelError
	case causeFull:
		return slog.LevelWarn // the operator has something to do
	case causeNone, causeCancelled, causeStopping, causeBusy, causeRequest:
		return slog.LevelInfo
	}
	return slog.LevelWarn
}

// statusFor maps an error to its HTTP status and, where Hugging Face
// clients look for one in X-Error-Code, its error code.
func statusFor(err error) (int, string) {
	return classify(err).status(err)
}

// status is the HTTP status, and the error code if it has one, of err,
// whose cause is c.
func (c cause) status(err error) (int, string) {
	switch c {
	case causeCancelled:
		return statusClientClosedRequest, ""
	case causeStopping, causeBusy:
		return http.StatusServiceUnavailable, ""
	case causeFull:
		// Not 503: that one clears by itself, and clients retry it. This
		// one waits for an operator, and Hugging Face clients do not retry
		// a 507.
		return http.StatusInsufficientStorage, ""
	case causeRequest:
		return requestStatus(err)
	case causeNotFound:
		return http.StatusNotFound, ""
	case causeUpstream, causeVerification:
		return http.StatusBadGateway, ""
	}
	return http.StatusInternalServerError, ""
}

// requestStatus is the status of a failure that is the request's own, and
// 0 for an error that is not one of those.
func requestStatus(err error) (int, string) {
	if errors.As(err, new(errTooLarge)) {
		return http.StatusRequestEntityTooLarge, ""
	}
	switch {
	case errors.Is(err, registry.ErrRepoNotFound):
		return http.StatusNotFound, hfCodeRepoNotFound
	case errors.Is(err, registry.ErrRevisionNotFound):
		return http.StatusNotFound, hfCodeRevisionNotFound
	case errors.Is(err, registry.ErrEntryNotFound), errors.Is(err, blob.ErrNotFound):
		return http.StatusNotFound, hfCodeEntryNotFound
	case errors.Is(err, registry.ErrTokenNotFound), errors.Is(err, registry.ErrNotFollowed):
		return http.StatusNotFound, ""
	case errors.Is(err, registry.ErrLocalRepo):
		return http.StatusConflict, ""
	case errors.Is(err, registry.ErrInvalid), errors.Is(err, registry.ErrBlobMissing), errors.Is(err, blob.ErrMismatch):
		return http.StatusBadRequest, ""
	case errors.Is(err, registry.ErrConflict):
		return http.StatusConflict, ""
	}
	return 0, ""
}

// failure decides what a client is told about err: the status, the error
// code if it has one, and the message. A failure of the server's own is
// logged in full here and its message replaced, so that no path, query or
// driver error reaches a client.
func (s *Server) failure(w http.ResponseWriter, r *http.Request, err error) (status int, code, msg string) {
	c := classify(err)
	status, code = c.status(err)
	msg = err.Error()
	if c == causeLocal {
		s.log.ErrorContext(r.Context(), "request failed", "method", r.Method, "path", r.URL.Path, "error", err)
		msg = internalErrorMessage
	}
	if c == causeBusy || c == causeStopping {
		w.Header().Set("Retry-After", strconv.Itoa(int(retryAfterBusy.Seconds())))
	}
	return status, code, msg
}

// fail writes err as the registry API's JSON error. An error that has a
// code carries it, and its message, in the headers as well, since the
// registry API's revision lookup is also read by Hugging Face clients.
func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	status, code, msg := s.failure(w, r, err)
	if code != "" {
		w.Header().Set("X-Error-Code", code)
		w.Header().Set("X-Error-Message", msg)
	}
	writeError(w, status, msg)
}

// hfFail writes err the way Hugging Face clients read one. Every Hugging
// Face route reports its errors through it or through hfError.
func (s *Server) hfFail(w http.ResponseWriter, r *http.Request, err error) {
	status, code, msg := s.failure(w, r, err)
	writeHFError(w, status, code, msg, nil)
}

// hfError writes a fixed message the way Hugging Face clients read one.
func hfError(w http.ResponseWriter, status int, msg string) {
	writeHFError(w, status, "", msg, nil)
}

// writeHFError is the one writer of errors on Hugging Face routes. The
// message goes in the body and always in X-Error-Message, which is what
// huggingface_hub shows; the code, when there is one, goes in X-Error-Code,
// which is what it decides the exception by. more is added to the body.
func writeHFError(w http.ResponseWriter, status int, code, msg string, more map[string]string) {
	if code != "" {
		w.Header().Set("X-Error-Code", code)
	}
	w.Header().Set("X-Error-Message", msg)
	body := map[string]string{"error": msg}
	for k, v := range more {
		body[k] = v
	}
	writeJSON(w, status, body)
}
