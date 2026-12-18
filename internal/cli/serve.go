// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/model-delivery/registry/internal/blob"
	"github.com/model-delivery/registry/internal/datadir"
	"github.com/model-delivery/registry/internal/mirror"
	"github.com/model-delivery/registry/internal/registry"
	"github.com/model-delivery/registry/internal/server"
)

// How the server is configured.
//
// Every setting that is not a secret has a flag and an environment
// variable: the flag wins, and the variable is the flag's default, which
// is why --help shows the value in effect. Secrets (the admin token, the
// upstream tokens, the S3 keys) are read from the environment only, because
// a command line shows in the process list and in shell history.

// Defaults of the server's settings.
const (
	defaultAddr    = ":8080"
	defaultDataDir = "./data"
	// defaultBackupKeep is how many scheduled backups are kept: two days of
	// hourly ones.
	defaultBackupKeep = 48
	// minBackupInterval is the most often scheduled backups may run.
	minBackupInterval = time.Minute
	// minSyncInterval is the most often followed repositories may be
	// checked against their upstream: each check asks the upstream for the
	// repository's refs, and a hub limits how often it is asked.
	minSyncInterval = 5 * time.Minute
)

// The formats log lines are written in.
const (
	logFormatText = "text"
	logFormatJSON = "json"
)

// The kinds of storage for model files.
const (
	storageFilesystem = "filesystem"
	storageS3         = "s3"
)

// What --help says about the settings that have no flag.
const (
	restoreEnvOnlyNote = `S3 keys are read from the environment only, never from flags, because a
command line shows in the process list and in shell history:
  REGISTRY_S3_ACCESS_KEY, REGISTRY_S3_SECRET_KEY
      (or AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY and AWS_SESSION_TOKEN)
`
	serveEnvOnlyNote = `Secrets are read from the environment only, never from flags, because a
command line shows in the process list and in shell history:
  REGISTRY_ADMIN_TOKEN        the admin token, applied at every start
  REGISTRY_ADMIN_TOKEN_FILE   or a file that holds it, such as a mounted secret
  REGISTRY_UPSTREAM_TOKEN     token for the upstream hub, for private and gated models;
                              with several upstreams, the first one's token
  REGISTRY_UPSTREAM_TOKEN_2, REGISTRY_UPSTREAM_TOKEN_3, ...
                              the token of the second, third, ... upstream,
                              sent to that upstream and nowhere else
  REGISTRY_S3_ACCESS_KEY, REGISTRY_S3_SECRET_KEY
      (or AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY and AWS_SESSION_TOKEN)
`
)

func cmdServe(e *env, args []string) error {
	c := newCommand(e, "serve", "serve [flags]")
	c.notes = serveEnvOnlyNote
	addr := c.String("addr", e.envOr("REGISTRY_ADDR", defaultAddr), "listen address (env REGISTRY_ADDR)")
	data := c.String("data", e.envOr("REGISTRY_DATA", defaultDataDir), "directory for the database and stored files (env REGISTRY_DATA)")
	upstream := c.String("upstream", e.envOr("REGISTRY_UPSTREAM", mirror.DefaultEndpoint), "hub to mirror from; or several, separated by commas, tried in that order, such as \"https://huggingface.co,https://models.example.com\"; one address means what it always has (env REGISTRY_UPSTREAM)")
	requireAuth := c.Bool("require-auth", c.envBool("REGISTRY_REQUIRE_AUTH"), "require a token for downloads and browsing too (env REGISTRY_REQUIRE_AUTH)")
	requireAdmin := c.Bool("require-admin-token", c.envBool("REGISTRY_REQUIRE_ADMIN_TOKEN"), "refuse to start without a supplied admin token instead of generating one and printing it (env REGISTRY_REQUIRE_ADMIN_TOKEN); use where logs are collected")
	pullThrough := c.Bool("pull-through", c.envBool("REGISTRY_PULL_THROUGH"), "fetch a model from the upstream hub the first time a client asks for one the registry does not hold (env REGISTRY_PULL_THROUGH); limit which with --pull-through-allow")
	var scopes stringList
	c.Var(&scopes, "upstream-scope", "the repositories an upstream is asked about, as N=patterns: its place in the --upstream list, then patterns in the form of --pull-through-allow, such as \"2=acme/*,datasets/acme/*\"; repeatable, once per upstream. An upstream with a scope is asked about nothing else, and a repository a scope matches is asked of no other upstream (env REGISTRY_UPSTREAM_SCOPE for the first, REGISTRY_UPSTREAM_SCOPE_2, ... for the others; any flag replaces them all)")
	allowList := c.String("pull-through-allow", e.getenv("REGISTRY_PULL_THROUGH_ALLOW"), "repositories pull-through may fetch: comma-separated patterns over namespace/name, or datasets/namespace/name for a dataset, such as \"meta-llama/*,*/*-GGUF,datasets/acme/*\"; empty allows all (env REGISTRY_PULL_THROUGH_ALLOW)")
	pullMaxFile := c.Int64("pull-through-max-file-bytes", c.envBytes("REGISTRY_PULL_THROUGH_MAX_FILE_BYTES"), "largest file pull-through fetches on demand, in bytes; 0 for no limit (env REGISTRY_PULL_THROUGH_MAX_FILE_BYTES)")
	pullMaxTotal := c.Int64("pull-through-max-total-bytes", c.envBytes("REGISTRY_PULL_THROUGH_MAX_TOTAL_BYTES"), "refuse a pull-through fetch, with 507 \"registry full\", that would take the bytes of every file the registry stores past this; stored files are still served, and uploads and mirrors are not refused; 0 for no bound (env REGISTRY_PULL_THROUGH_MAX_TOTAL_BYTES)")
	envConcurrency, envTimeout, err := pullThroughSettings(e)
	c.noteEnv(err)
	pullConcurrency := c.Int("pull-through-concurrency", envConcurrency, "how many files pull-through and syncs together fetch from the upstream at once; requests without a token may start fetches in all but one of them (env REGISTRY_PULL_THROUGH_CONCURRENCY)")
	pullTimeout := c.Duration("pull-through-timeout", envTimeout, "the most time one pull-through fetch may take once it has started, such as 12h; at least a minute (env REGISTRY_PULL_THROUGH_TIMEOUT)")
	pullStream := c.Bool("pull-through-stream", c.envBoolOr("REGISTRY_PULL_THROUGH_STREAM", true), "send a file pull-through is fetching to the clients waiting for it while it arrives, holding back its end until it is verified; =false sends nothing until the file is stored (env REGISTRY_PULL_THROUGH_STREAM)")
	maxBlob := c.Int64("max-blob-bytes", c.envBytes("REGISTRY_MAX_BLOB_BYTES"), "largest single file an upload may store, in bytes; 0 for no limit (env REGISTRY_MAX_BLOB_BYTES)")
	envEvery, envKeep, err := backupSettings(e)
	c.noteEnv(err)
	backupEvery := c.Duration("backup-interval", envEvery, "take a metadata backup this often, such as 1h; at least a minute; 0 for no scheduled backups (env REGISTRY_BACKUP_INTERVAL)")
	backupKeep := c.Int("backup-keep", envKeep, "how many stored backups to keep; 0 keeps every one (env REGISTRY_BACKUP_KEEP)")
	envSync, err := syncSettings(e)
	c.noteEnv(err)
	syncEvery := c.Duration("sync-interval", envSync, "check each followed repository against the upstream this often and mirror what has moved, such as 1h; at least 5m; 0 for no scheduled syncs (env REGISTRY_SYNC_INTERVAL)")
	restoreEmpty := c.Bool("restore-if-empty", c.envBool("REGISTRY_RESTORE_IF_EMPTY"), "when the data directory has no database, start from the newest stored backup (env REGISTRY_RESTORE_IF_EMPTY)")
	storage := c.storageFlags("where model files are kept: filesystem or s3 (env REGISTRY_STORAGE); s3 is configured with the --s3-* flags")
	s3Redirect := c.Bool("s3-redirect", c.envBool("REGISTRY_S3_REDIRECT"), "with s3 storage, answer downloads with a redirect to a signed URL on the object store instead of streaming them through the registry (env REGISTRY_S3_REDIRECT)")
	logFormat := c.String("log-format", e.envOr("REGISTRY_LOG_FORMAT", logFormatText), "how log lines are written: text (key=value) or json, one object per line (env REGISTRY_LOG_FORMAT)")
	logLevel := c.String("log-level", e.envOr("REGISTRY_LOG_LEVEL", "info"), "the least severe log lines written: debug, info, warn or error (env REGISTRY_LOG_LEVEL)")
	accessLog := c.Bool("access-log", c.envBool("REGISTRY_ACCESS_LOG"), "log one line for each request when it has been answered: method, path, status, bytes, time taken, token name and ids; health checks and metrics scrapes that succeed are left out (env REGISTRY_ACCESS_LOG)")
	if _, err := c.parse(args, 0, 0); err != nil {
		return err
	}
	log, err := newLogger(e.stderr, *logFormat, *logLevel)
	if err != nil {
		return err
	}

	if err := checkBackupSettings(*backupEvery, *backupKeep); err != nil {
		return err
	}
	if *pullConcurrency < 1 {
		return usagef("--pull-through-concurrency must be a whole number of at least 1; got %d", *pullConcurrency)
	}
	if *pullTimeout < time.Minute {
		return usagef("--pull-through-timeout must be a duration of at least a minute, such as 12h; got %s", *pullTimeout)
	}
	if *syncEvery != 0 && *syncEvery < minSyncInterval {
		return usagef("--sync-interval must be a duration of at least five minutes, such as 1h or 15m; got %s", *syncEvery)
	}
	for name, limit := range map[string]int64{"--pull-through-max-file-bytes": *pullMaxFile, "--pull-through-max-total-bytes": *pullMaxTotal, "--max-blob-bytes": *maxBlob} {
		if limit < 0 {
			return usagef("%s must be a whole number of bytes, 0 for no limit; got %d", name, limit)
		}
	}
	allow, err := pullThroughAllow(*allowList)
	if err != nil {
		return err
	}
	upstreams, err := upstreamSettings(e, *upstream, scopes)
	if err != nil {
		return err
	}
	// This process owns the data directory from here on, so whatever a
	// previous run left half-received is cleared, once, before anything
	// new is staged. No other command does this.
	if err := datadir.Dir(*data).ClearStaging(); err != nil {
		return err
	}
	store, err := storage.open(e, *data)
	if err != nil {
		return err
	}
	redirect := *s3Redirect && *storage.kind == storageS3
	if *storage.kind == storageS3 {
		log.Info("storing model files in S3", "bucket", *storage.bucket, "endpoint", *storage.endpoint, "prefix", *storage.prefix, "redirect_downloads", redirect)
	}
	if *restoreEmpty {
		if err := restoreIfEmpty(e, *data, store, log); err != nil {
			return err
		}
	}

	reg, err := registry.Open(e.ctx, *data, store)
	if err != nil {
		return fmt.Errorf("open data directory %s: %w", *data, err)
	}
	defer func() { _ = reg.Close() }()

	if err := bootstrapAdmin(e, reg, log, *requireAdmin); err != nil {
		return err
	}
	if *pullThrough && !*requireAuth && len(allow) == 0 {
		// Anyone who can reach the registry can then make it download any
		// public model, which is fine on a private network and not on a public one.
		log.Warn("pull-through is on with open downloads and no allow list: anyone who can reach this registry can make it fetch and store any upstream model; set REGISTRY_REQUIRE_AUTH or REGISTRY_PULL_THROUGH_ALLOW unless the network is private")
	}

	handler := server.New(reg, server.Config{
		AnonymousRead:     !*requireAuth,
		Upstreams:         upstreams,
		RedirectDownloads: redirect,
		PullThrough:       *pullThrough,
		PullThroughAllow:  allow,
		BackupKeep:        *backupKeep,
		SyncInterval:      *syncEvery,
		Version:           Version,
		Logger:            log,
		AccessLog:         *accessLog,

		PullThroughMaxFileBytes:  *pullMaxFile,
		PullThroughMaxTotalBytes: *pullMaxTotal,
		PullThroughConcurrency:   *pullConcurrency,
		PullThroughTimeout:       *pullTimeout,
		PullThroughNoStream:      !*pullStream,
		MaxBlobBytes:             *maxBlob,
	})
	ln, err := (&net.ListenConfig{}).Listen(e.ctx, "tcp", *addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", *addr, err)
	}
	// No read or write timeout: model files are large and transfers are
	// long. Slow-header attacks are still bounded, and the handlers of the
	// small JSON and form routes set a deadline for their own bodies.
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: readHeaderTimeout, IdleTimeout: idleTimeout}
	shown := make([]string, len(upstreams))
	for i, u := range upstreams {
		shown[i] = mirror.Redacted(u.URL)
	}
	if len(upstreams) > 1 || len(upstreams[0].Scope) > 0 {
		for i, u := range upstreams {
			attrs := []any{"position", i + 1, "url", shown[i], "token", u.Token != ""}
			if len(u.Scope) > 0 {
				attrs = append(attrs, "scope", strings.Join(u.Scope, ","))
			}
			log.Info("upstream", attrs...)
		}
	}
	if *syncEvery > 0 {
		log.Info("scheduled syncs of followed repositories are on", "every", syncEvery.String())
	}
	var backups func(context.Context)
	if *backupEvery > 0 {
		log.Info("scheduled metadata backups are on", "every", backupEvery.String(), "keep", *backupKeep)
		backups = func(ctx context.Context) {
			ticker := time.NewTicker(*backupEvery)
			defer ticker.Stop()
			runBackups(ctx, reg, ticker.C, *backupKeep, log)
		}
	}
	// The last line of the start: whatever reads the log for the address
	// has by then been told everything else that is on.
	log.Info("registry listening", "addr", ln.Addr().String(), "data", *data, "upstream", strings.Join(shown, ","),
		"anonymous_read", !*requireAuth, "pull_through", *pullThrough, "pull_through_stream", *pullThrough && *pullStream, "version", Version)
	// The registry is closed (deferred, above) only after this returns.
	return serve(e.ctx, srv, ln, handler, backups, stopLimits{grace: shutdownGrace, final: handlerFinalWait}, log)
}

// Time limits of the HTTP server and of stopping it.
const (
	// readHeaderTimeout is how long a client may take to send a request's
	// headers.
	readHeaderTimeout = 15 * time.Second
	// idleTimeout is how long a connection with no request on it is kept.
	idleTimeout = 2 * time.Minute
	// shutdownGrace is how long stopping waits for transfers in flight and
	// for the server's own work before it gives up on them.
	shutdownGrace = 30 * time.Second
	// handlerFinalWait is how long stopping then waits for the requests it
	// cut off to return.
	handlerFinalWait = 10 * time.Second
)

// stopLimits bounds how long serve waits once it is told to stop.
type stopLimits struct {
	// grace is how long requests in flight and the server's own work have
	// to finish by themselves.
	grace time.Duration
	// final is how long the requests still running after grace, which are
	// then cancelled and cut off, have to return.
	final time.Duration
}

// serve answers requests on ln until ctx ends, then stops everything this
// process runs against the registry and returns once all of it has stopped.
// Three things are stopped:
//
//   - requests in flight, which the HTTP server waits for until grace runs
//     out. Then their contexts are cancelled, their connections cut, and
//     their handlers waited for, up to final;
//   - the server's own work, which no request owns: pull-through fetches,
//     syncs of followed repositories and their schedule, all cancelled and
//     waited for (server.Server.Shutdown) until grace runs out;
//   - background, the scheduled-backup loop when there is one, which runs
//     on a context that ends here.
//
// The caller closes the registry after serve returns, so serve returns only
// once every request handler has: one still running could read and write a
// closed registry. The one exception is a handler that does not return
// within final of being cancelled, which is a bug; serve then logs it as an
// error and returns all the same, rather than never.
func serve(ctx context.Context, srv *http.Server, ln net.Listener, handler *server.Server, background func(context.Context), limits stopLimits, log *slog.Logger) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	backgroundDone := make(chan struct{})
	go func() {
		defer close(backgroundDone)
		if background != nil {
			background(ctx)
		}
	}()

	// Every request runs on a context that serve cancels when it gives up
	// waiting, and is counted until its handler returns.
	requests, cancelRequests := context.WithCancel(context.Background())
	defer cancelRequests()
	srv.BaseContext = func(net.Listener) context.Context { return requests }
	inFlight := &handlers{}
	srv.Handler = inFlight.wrap(srv.Handler)

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()
	var failed error
	select {
	case failed = <-serveErr: // the listener failed; stop the rest all the same
	case <-ctx.Done():
		log.InfoContext(ctx, "shutting down; waiting for transfers in flight")
	}
	stop()

	deadline, cancel := context.WithTimeout(context.Background(), limits.grace)
	defer cancel()
	// Requests and fetches are stopped at the same time, not one after the
	// other: a request can be waiting on a fetch, and is answered as soon
	// as the fetch is cancelled.
	httpStopped := make(chan error, 1)
	go func() { httpStopped <- srv.Shutdown(deadline) }()
	if err := handler.Shutdown(deadline); err != nil {
		log.WarnContext(ctx, "stopped waiting for pull-through fetches and syncs", "error", err)
	}
	if err := <-httpStopped; errors.Is(err, context.DeadlineExceeded) {
		log.WarnContext(ctx, "the grace period is over; cutting off the requests still in flight", "grace", limits.grace.String())
	} else if err != nil && failed == nil {
		failed = err
	}
	// Whatever is still running is told to stop, and its connection cut.
	cancelRequests()
	_ = srv.Close()
	select {
	case <-inFlight.stopped():
	case <-time.After(limits.final):
		log.ErrorContext(ctx, "a request handler did not return after it was cancelled; the registry is closed while it may still be using it",
			"running", inFlight.count(), "waited", limits.final.String())
	}
	select {
	case <-backgroundDone:
	case <-deadline.Done():
		log.WarnContext(ctx, "stopped waiting for a scheduled backup that was still running")
	}
	return failed
}

// handlers counts the request handlers running, so that serve can wait for
// them. Once it has started waiting, no new handler is started.
type handlers struct {
	mu      sync.Mutex
	running int
	closing bool
	idle    chan struct{} // closed once closing and nothing runs
}

// wrap counts next's calls.
func (h *handlers) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !h.enter() {
			http.Error(w, "the registry is stopping; try again shortly", http.StatusServiceUnavailable)
			return
		}
		defer h.leave()
		next.ServeHTTP(w, r)
	})
}

func (h *handlers) enter() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closing {
		return false
	}
	h.running++
	return true
}

func (h *handlers) leave() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.running--
	if h.closing && h.running == 0 {
		close(h.idle)
	}
}

// stopped refuses new handlers, and is closed once none is running.
func (h *handlers) stopped() <-chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.closing {
		h.closing = true
		h.idle = make(chan struct{})
		if h.running == 0 {
			close(h.idle)
		}
	}
	return h.idle
}

func (h *handlers) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.running
}

// storageFlags are the settings that say where model files are kept. serve
// and restore both take them, since both open the storage.
type storageFlags struct {
	kind, bucket, endpoint, region, prefix *string
}

// storageFlags declares --storage, with the given help text, and the
// --s3-* flags.
func (c *command) storageFlags(kindUsage string) *storageFlags {
	e := c.e
	return &storageFlags{
		kind:     c.String("storage", e.envOr("REGISTRY_STORAGE", storageFilesystem), kindUsage),
		bucket:   c.String("s3-bucket", e.getenv("REGISTRY_S3_BUCKET"), "with s3 storage: the bucket, which must exist (env REGISTRY_S3_BUCKET)"),
		endpoint: c.String("s3-endpoint", e.getenv("REGISTRY_S3_ENDPOINT"), "with s3 storage: the service's URL; empty for AWS (env REGISTRY_S3_ENDPOINT)"),
		region:   c.String("s3-region", e.envOr("REGISTRY_S3_REGION", e.getenv("AWS_REGION")), "with s3 storage: the region (env REGISTRY_S3_REGION, then AWS_REGION)"),
		prefix:   c.String("s3-prefix", e.getenv("REGISTRY_S3_PREFIX"), "with s3 storage: a prefix for every object key, to share a bucket (env REGISTRY_S3_PREFIX)"),
	}
}

// open builds the storage backend the settings name. The S3 keys are the
// part of its configuration that has no flag.
func (s *storageFlags) open(e *env, data string) (blob.Store, error) {
	switch *s.kind {
	case storageFilesystem:
		return blob.NewFS(data)
	case storageS3:
		if *s.bucket == "" {
			return nil, usagef("--storage s3 needs a bucket: set --s3-bucket or REGISTRY_S3_BUCKET")
		}
		return blob.NewS3(e.ctx, blob.S3Config{
			Endpoint:     *s.endpoint,
			Region:       *s.region,
			Bucket:       *s.bucket,
			Prefix:       *s.prefix,
			AccessKey:    e.envOr("REGISTRY_S3_ACCESS_KEY", e.getenv("AWS_ACCESS_KEY_ID")),
			SecretKey:    e.envOr("REGISTRY_S3_SECRET_KEY", e.getenv("AWS_SECRET_ACCESS_KEY")),
			SessionToken: e.getenv("AWS_SESSION_TOKEN"),
			StagingDir:   datadir.Dir(data).Staging(),
		})
	}
	return nil, usagef("unknown --storage %q: use %s or %s", *s.kind, storageFilesystem, storageS3)
}

// lastNumberedToken is the highest n for which REGISTRY_UPSTREAM_TOKEN_<n>
// and REGISTRY_UPSTREAM_SCOPE_<n> are looked at. A token numbered beyond the list up to it stops the server;
// the environment cannot be listed, so a limit there has to be.
const lastNumberedToken = 99

// upstreamSettings reads the upstreams: --upstream, one address or several
// separated by commas in the order they are tried, each with its token.
//
// A token is a secret, so it comes from the environment only, and it is
// tied to its upstream by position: REGISTRY_UPSTREAM_TOKEN is the first
// upstream's, as it always was, and REGISTRY_UPSTREAM_TOKEN_<n> the n-th's
// from the second on. Each goes to its own upstream and nowhere else. A
// numbered token with no upstream at its position stops the server, and
// so does REGISTRY_UPSTREAM_TOKEN_1, which would be a second name for the
// first's: a token that names no configured upstream is a mistake that
// could send it somewhere it was not meant for once the list changes.
//
// One address, with no comma, is used exactly as given, as it always was.
//
// Each upstream's scope comes from scopeFlags, the --upstream-scope flags,
// when any is given, and otherwise from the environment, numbered as the
// tokens are (upstreamScopes).
func upstreamSettings(e *env, value string, scopeFlags []string) ([]server.UpstreamConfig, error) {
	const setting = "REGISTRY_UPSTREAM (--upstream)"
	var urls []string
	switch {
	case strings.TrimSpace(value) == "":
		urls = []string{mirror.DefaultEndpoint}
	case !strings.Contains(value, ","):
		urls = []string{value}
	default:
		for i, u := range strings.Split(value, ",") {
			if u = strings.TrimSpace(u); u == "" {
				return nil, usagef("%s: upstream %d of %q is empty; separate the addresses with single commas", setting, i+1, value)
			}
			urls = append(urls, u)
		}
	}
	out := make([]server.UpstreamConfig, len(urls))
	list := make([]*mirror.Upstream, len(urls))
	for i, u := range urls {
		out[i].URL = u
		list[i] = &mirror.Upstream{Endpoint: u}
	}
	if _, err := mirror.NewUpstreams(list, nil, nil); err != nil {
		return nil, usagef("%s: %v", setting, err)
	}
	if err := upstreamScopes(e, out, scopeFlags); err != nil {
		return nil, err
	}
	out[0].Token = e.getenv("REGISTRY_UPSTREAM_TOKEN")
	if e.getenv("REGISTRY_UPSTREAM_TOKEN_1") != "" {
		return nil, usagef("REGISTRY_UPSTREAM_TOKEN_1 is set: the first upstream's token is REGISTRY_UPSTREAM_TOKEN, and the numbered ones start at 2")
	}
	for n := 2; n <= lastNumberedToken; n++ {
		token := e.getenv(fmt.Sprintf("REGISTRY_UPSTREAM_TOKEN_%d", n))
		switch {
		case token == "":
		case n > len(out):
			return nil, usagef("REGISTRY_UPSTREAM_TOKEN_%d is set, but %s lists %d upstream(s): a numbered token is sent to the upstream at that place in the list, and there is none; remove the variable, or add the upstream it is for",
				n, setting, len(out))
		default:
			out[n-1].Token = token
		}
	}
	return out, nil
}

// upstreamScopes sets the scope of each upstream in out: from the
// --upstream-scope flags (N=patterns) when any is given, and otherwise from
// REGISTRY_UPSTREAM_SCOPE (the first's) and REGISTRY_UPSTREAM_SCOPE_<n>.
// As with the tokens, a scope for a place the list does not have stops the
// server, and so does REGISTRY_UPSTREAM_SCOPE_1, and a pattern that cannot
// match any repository is refused.
func upstreamScopes(e *env, out []server.UpstreamConfig, flags []string) error {
	set := func(setting string, pos int, list string) error {
		if pos < 1 || pos > len(out) {
			return usagef("%s names upstream %d, but REGISTRY_UPSTREAM (--upstream) lists %d upstream(s): a scope is for the upstream at that place in the list; remove it, or add the upstream it is for",
				setting, pos, len(out))
		}
		if out[pos-1].Scope != nil {
			return usagef("%s: upstream %d is given a scope twice; list all of its patterns once, separated by commas", setting, pos)
		}
		var scope []string
		for _, pattern := range strings.Split(list, ",") {
			if pattern = strings.TrimSpace(pattern); pattern == "" {
				continue
			}
			if err := mirror.CheckScopePattern(pattern); err != nil {
				return usagef("%s: %v", setting, err)
			}
			scope = append(scope, pattern)
		}
		if len(scope) == 0 {
			return usagef("%s: the scope of upstream %d has no pattern; leave it out for an upstream asked about everything no scope claims", setting, pos)
		}
		out[pos-1].Scope = scope
		return nil
	}
	if len(flags) > 0 {
		for _, f := range flags {
			n, list, ok := strings.Cut(f, "=")
			pos, err := strconv.Atoi(strings.TrimSpace(n))
			if !ok || err != nil {
				return usagef("--upstream-scope %q: write the upstream's place in the list, then =, then its patterns, such as 2=acme/*,datasets/acme/*", f)
			}
			if err := set("--upstream-scope", pos, list); err != nil {
				return err
			}
		}
		return nil
	}
	if e.getenv("REGISTRY_UPSTREAM_SCOPE_1") != "" {
		return usagef("REGISTRY_UPSTREAM_SCOPE_1 is set: the first upstream's scope is REGISTRY_UPSTREAM_SCOPE, and the numbered ones start at 2")
	}
	if v := e.getenv("REGISTRY_UPSTREAM_SCOPE"); v != "" {
		if err := set("REGISTRY_UPSTREAM_SCOPE", 1, v); err != nil {
			return err
		}
	}
	for n := 2; n <= lastNumberedToken; n++ {
		name := fmt.Sprintf("REGISTRY_UPSTREAM_SCOPE_%d", n)
		if v := e.getenv(name); v != "" {
			if err := set(name, n, v); err != nil {
				return err
			}
		}
	}
	return nil
}

// pullThroughAllow reads the allow list: patterns separated by commas.
func pullThroughAllow(list string) ([]string, error) {
	var allow []string
	for _, pattern := range strings.Split(list, ",") {
		if pattern = strings.TrimSpace(pattern); pattern == "" {
			continue
		}
		if err := mirror.CheckPattern(pattern); err != nil {
			return nil, usagef("REGISTRY_PULL_THROUGH_ALLOW (--pull-through-allow): %v", err)
		}
		allow = append(allow, pattern)
	}
	return allow, nil
}

// newLogger is the server's logger: lines of the given format, written to
// w, at the given level and above. A format or level it does not know is a
// usage error naming the setting.
func newLogger(w io.Writer, format, level string) (*slog.Logger, error) {
	var lvl slog.Level
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug":
		lvl = slog.LevelDebug
	case "info":
		lvl = slog.LevelInfo
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		return nil, usagef("REGISTRY_LOG_LEVEL (--log-level) must be debug, info, warn or error; got %q", level)
	}
	switch strings.ToLower(strings.TrimSpace(format)) {
	case logFormatText:
		return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: lvl})), nil
	case logFormatJSON:
		return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: lvl, ReplaceAttr: durationsInMilliseconds})), nil
	}
	return nil, usagef("REGISTRY_LOG_FORMAT (--log-format) must be %s or %s; got %q", logFormatText, logFormatJSON, format)
}

// durationsInMilliseconds writes a duration in a JSON log line as a number
// of milliseconds, with a fraction. slog's own form is nanoseconds, which
// nothing downstream expects. Text lines keep the form "1.5s".
func durationsInMilliseconds(_ []string, a slog.Attr) slog.Attr {
	if a.Value.Kind() == slog.KindDuration {
		a.Value = slog.Float64Value(float64(a.Value.Duration()) / float64(time.Millisecond))
	}
	return a
}

// backupSettings reads the schedule for metadata backups from the
// environment: how often, and how many to keep.
func backupSettings(e *env) (every time.Duration, keep int, err error) {
	keep = defaultBackupKeep
	if v := e.getenv("REGISTRY_BACKUP_KEEP"); v != "" {
		keep, err = strconv.Atoi(v)
		if err != nil || keep < 0 {
			return 0, 0, usagef("REGISTRY_BACKUP_KEEP must be a number, 0 to keep every backup; got %q", v)
		}
	}
	if v := e.getenv("REGISTRY_BACKUP_INTERVAL"); v != "" {
		every, err = time.ParseDuration(v)
		if err != nil || every < minBackupInterval {
			return 0, 0, usagef("REGISTRY_BACKUP_INTERVAL must be a duration of at least a minute, such as 1h or 30m; got %q", v)
		}
	}
	return every, keep, nil
}

// syncSettings reads how often followed repositories are checked from the
// environment; unset means never on a schedule.
func syncSettings(e *env) (time.Duration, error) {
	v := e.getenv("REGISTRY_SYNC_INTERVAL")
	if v == "" {
		return 0, nil
	}
	every, err := time.ParseDuration(v)
	if err != nil || (every != 0 && every < minSyncInterval) {
		return 0, usagef("REGISTRY_SYNC_INTERVAL must be a duration of at least five minutes, such as 1h or 15m, or 0 for none; got %q", v)
	}
	return every, nil
}

// pullThroughSettings reads how many files pull-through fetches at once and
// how long one may take, as their flags' defaults.
func pullThroughSettings(e *env) (concurrency int, timeout time.Duration, err error) {
	concurrency, timeout = server.DefaultPullThroughConcurrency, server.DefaultPullThroughTimeout
	if v := e.getenv("REGISTRY_PULL_THROUGH_CONCURRENCY"); v != "" {
		concurrency, err = strconv.Atoi(v)
		if err != nil || concurrency < 1 {
			return 0, 0, usagef("REGISTRY_PULL_THROUGH_CONCURRENCY must be a whole number of at least 1; got %q", v)
		}
	}
	if v := e.getenv("REGISTRY_PULL_THROUGH_TIMEOUT"); v != "" {
		timeout, err = time.ParseDuration(v)
		if err != nil || timeout < time.Minute {
			return 0, 0, usagef("REGISTRY_PULL_THROUGH_TIMEOUT must be a duration of at least a minute, such as 12h; got %q", v)
		}
	}
	return concurrency, timeout, nil
}

// checkBackupSettings holds the schedule given by flags to the rules
// backupSettings holds the environment to. An interval of 0 means no
// scheduled backups.
func checkBackupSettings(every time.Duration, keep int) error {
	if keep < 0 {
		return usagef("--backup-keep must be a number, 0 to keep every backup; got %d", keep)
	}
	if every != 0 && every < minBackupInterval {
		return usagef("--backup-interval must be a duration of at least a minute, such as 1h or 30m; got %s", every)
	}
	return nil
}

// runBackups takes a metadata backup each time tick delivers, until ctx
// ends. The caller owns the ticker, so a test can send the ticks itself. A
// failed backup is logged and the schedule carries on.
func runBackups(ctx context.Context, reg *registry.Registry, tick <-chan time.Time, keep int, log *slog.Logger) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick:
			res, err := reg.Backup(ctx, keep)
			if err != nil {
				log.ErrorContext(ctx, "scheduled metadata backup failed", "error", err)
				continue
			}
			log.InfoContext(ctx, "metadata backup stored", "name", res.Backup.Name, "bytes", res.Backup.Size,
				"repos", res.Contents.Repos, "revisions", res.Contents.Revisions)
			if res.PruneErr != nil {
				log.WarnContext(ctx, "the backup was stored, but old backups beyond the number to keep could not be removed", "keep", keep, "error", res.PruneErr)
			}
		}
	}
}

// restoreIfEmpty installs the newest stored backup when the data directory
// has no database. It is for a registry whose disk does not outlive it: a
// replacement starts from the last backup instead of from nothing. A data
// directory that already has a database is never touched.
func restoreIfEmpty(e *env, data string, store blob.Store, log *slog.Logger) error {
	if _, err := os.Stat(datadir.Dir(data).Database()); err == nil {
		return nil
	}
	res, err := registry.RestoreBackup(e.ctx, data, store, "", false)
	switch {
	case errors.Is(err, blob.ErrArchiveNotFound):
		log.Info("no database and no stored backup: starting as a new registry")
		return nil
	case err != nil:
		return fmt.Errorf("REGISTRY_RESTORE_IF_EMPTY: restore the newest backup: %w", err)
	}
	log.Info("restored the metadata database from the newest stored backup", "backup", res.Backup,
		"repos", res.Contents.Repos, "revisions", res.Contents.Revisions)
	return nil
}

// noteEnv remembers the first environment variable whose value could not
// be read, for parse to report.
func (c *command) noteEnv(err error) {
	if err != nil && c.envErr == nil {
		c.envErr = err
	}
}

// envBool reads an on/off variable to use as its flag's default. A value
// that cannot be read is noted, and reported once the flags are parsed.
func (c *command) envBool(key string) bool {
	return c.envBoolOr(key, false)
}

// envBoolOr is envBool for a setting that is unset when the variable is.
func (c *command) envBoolOr(key string, unset bool) bool {
	b, err := envBoolOr(c.e, key, unset)
	c.noteEnv(err)
	return b
}

// envBytes reads a size limit to use as its flag's default, likewise.
func (c *command) envBytes(key string) int64 {
	n, err := envBytes(c.e, key)
	c.noteEnv(err)
	return n
}

// envBytes reads an optional size limit in bytes; unset or 0 means none.
func envBytes(e *env, key string) (int64, error) {
	v := e.getenv(key)
	if v == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return 0, usagef("%s must be a whole number of bytes, 0 for no limit; got %q", key, v)
	}
	return n, nil
}

// envBool reads an on/off setting; unset means off. It accepts what
// strconv.ParseBool does (1, t, true, 0, f, false, in its spellings) and
// yes, no, on and off in any case. Anything else is an error: a setting
// such as REGISTRY_REQUIRE_AUTH must not be quietly off because it was
// written in a way this does not know.
func envBool(e *env, key string) (bool, error) {
	return envBoolOr(e, key, false)
}

// envBoolOr reads an on/off setting as envBool does, for one that is on
// unless turned off: unset is the value the setting has when the variable
// is not set or is empty.
func envBoolOr(e *env, key string, unset bool) (bool, error) {
	v := strings.TrimSpace(e.getenv(key))
	if v == "" {
		return unset, nil
	}
	if b, err := strconv.ParseBool(v); err == nil {
		return b, nil
	}
	switch strings.ToLower(v) {
	case "yes", "on":
		return true, nil
	case "no", "off":
		return false, nil
	}
	return false, usagef("%s must be true or false (1, t, yes and on are also read as true; 0, f, no and off as false); got %q", key, v)
}

// recommendedAdminTokenLen is the length below which a supplied admin token
// draws a warning at start. `openssl rand -hex 24` gives 48 characters.
const recommendedAdminTokenLen = 32

// bootstrapAdmin makes sure someone can administer the registry. A token in
// REGISTRY_ADMIN_TOKEN is applied on every start; otherwise a fresh
// registry mints one and prints it once.
//
// Where logs are collected (a container platform), printing a token puts a
// credential in the log store. There, supply the token (from a mounted
// secret with REGISTRY_ADMIN_TOKEN_FILE, or from REGISTRY_ADMIN_TOKEN) and
// set requireSupplied, which refuses to start rather than mint and print.
func bootstrapAdmin(e *env, reg *registry.Registry, log *slog.Logger, requireSupplied bool) error {
	ctx := e.ctx
	secret, source := e.getenv("REGISTRY_ADMIN_TOKEN"), "REGISTRY_ADMIN_TOKEN"
	if file := e.getenv("REGISTRY_ADMIN_TOKEN_FILE"); file != "" {
		if secret != "" {
			return usagef("set REGISTRY_ADMIN_TOKEN or REGISTRY_ADMIN_TOKEN_FILE, not both")
		}
		raw, err := os.ReadFile(file) //nolint:gosec // G304: the operator names this file in the server's own configuration.
		if err != nil {
			return fmt.Errorf("read REGISTRY_ADMIN_TOKEN_FILE: %w", err)
		}
		// Secret files usually end with a newline; it is not part of the token.
		secret, source = strings.TrimSpace(string(raw)), "REGISTRY_ADMIN_TOKEN_FILE"
		if secret == "" {
			return fmt.Errorf("REGISTRY_ADMIN_TOKEN_FILE %s is empty", file)
		}
	}
	if secret != "" {
		if err := reg.SetToken(ctx, "admin", registry.RoleAdmin, secret, true); err != nil {
			return fmt.Errorf("apply %s: %w", source, err)
		}
		log.InfoContext(ctx, "admin token set from "+source)
		if len(secret) < recommendedAdminTokenLen {
			// Shorter tokens are still accepted, as they always were (below
			// minTokenSecret, 16, SetToken refuses them). The length matters
			// because the token's hash is in the database and in every
			// backup, where candidates can be tried offline.
			log.WarnContext(ctx, fmt.Sprintf("the admin token from %s is shorter than %d characters: use a long random one, for example from `openssl rand -hex 24`; "+
				"its hash is stored in the database and in every backup, where a short or guessable token can be found by trying candidates",
				source, recommendedAdminTokenLen))
		}
		return nil
	}
	toks, err := reg.ListTokens(ctx)
	if err != nil {
		return err
	}
	if len(toks) > 0 {
		return nil
	}
	if requireSupplied {
		return usagef("this registry has no access tokens and none was supplied: set REGISTRY_ADMIN_TOKEN_FILE or REGISTRY_ADMIN_TOKEN (REGISTRY_REQUIRE_ADMIN_TOKEN is on, so one will not be generated and printed)")
	}
	secret, err = reg.CreateToken(ctx, "admin", registry.RoleAdmin)
	if err != nil {
		return err
	}
	fmt.Fprintf(e.stderr, "\nFirst start: created an admin token. It is shown only this once.\n\n    %s\n\n"+
		"Use it with:  export MODELCTL_TOKEN=%s\n\n", secret, secret)
	return nil
}
