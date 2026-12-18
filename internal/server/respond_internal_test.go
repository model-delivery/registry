// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/model-delivery/registry/internal/blob"
	"github.com/model-delivery/registry/internal/kit"
	"github.com/model-delivery/registry/internal/mirror"
	"github.com/model-delivery/registry/internal/registry"
)

// Every error a handler can be given has one status, and the ones Hugging
// Face clients act on have a code.
func TestStatusFor(t *testing.T) {
	t.Parallel()
	wrapped := func(err error) error { return fmt.Errorf("while doing something: %w", err) }
	tests := []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"unknown repository", wrapped(registry.ErrRepoNotFound), 404, "RepoNotFound"},
		{"unknown revision", wrapped(registry.ErrRevisionNotFound), 404, "RevisionNotFound"},
		{"unknown file", wrapped(registry.ErrEntryNotFound), 404, "EntryNotFound"},
		{"blob not stored", wrapped(blob.ErrNotFound), 404, "EntryNotFound"},
		{"unknown token", registry.ErrTokenNotFound, 404, ""},
		{"invalid input", wrapped(registry.ErrInvalid), 400, ""},
		{"blob not uploaded", registry.ErrBlobMissing, 400, ""},
		{"upload does not match its digest", wrapped(blob.ErrMismatch), 400, ""},
		{"conflict", registry.ErrConflict, 409, ""},
		// On the registry API a branch that moved is a conflict like any
		// other; only the Hugging Face commit route answers it 412.
		{"a branch that moved", wrapped(registry.ErrBranchMoved), 409, ""},
		{"not found upstream", wrapped(mirror.ErrUpstreamNotFound), 404, ""},
		{"upstream denied access", mirror.ErrUpstreamAuth, 502, ""},
		{"upstream pointed somewhere unsafe", mirror.ErrUnsafeUpstream, 502, ""},
		{"over a size limit", wrapped(errTooLarge{"too large"}), 413, ""},
		{"too many fetches waiting", errPullBusy, 503, ""},
		{"the registry is full", wrapped(errRegistryFull{path: "model.bin", size: 10, limit: 5}), 507, ""},
		{"the server is stopping", errShuttingDown, 503, ""},
		{"the client went away", wrapped(context.Canceled), statusClientClosedRequest, ""},
		{"anything else", errors.New("disk on fire"), 500, ""},
		{"a deadline", context.DeadlineExceeded, 500, ""},

		// A pull-through failure is the upstream's or the registry's own,
		// and the wrapper decides, not what is inside it.
		{"upstream failure during pull-through", errUpstream{errors.New("connection reset")}, 502, ""},
		{"upstream sent the wrong bytes", errUpstream{wrapped(blob.ErrMismatch)}, 502, ""},
		{"upstream lost the file", errUpstream{mirror.ErrUpstreamNotFound}, 502, ""},
		{"local failure during pull-through", errInternal{errors.New("no space left on device")}, 500, ""},
		{"local failure that looks like bad input", errInternal{wrapped(registry.ErrInvalid)}, 500, ""},
		{"local failure that looks like not found", errInternal{registry.ErrEntryNotFound}, 500, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			status, code := statusFor(tc.err)
			if status != tc.status || code != tc.code {
				t.Fatalf("statusFor(%v) = %d %q, want %d %q", tc.err, status, code, tc.status, tc.code)
			}
		})
	}
	if statusClientClosedRequest != 499 {
		t.Fatalf("the status for a cancelled request is %d; proxies and log readers know it as 499", statusClientClosedRequest)
	}
}

// upstreamFailures are errors as the mirror package returns them when an
// upstream misbehaves: what it marks as the upstream's doing cannot be made
// outside it, so a small hub is asked. invalid is a listing the registry
// does not accept (a repository id that is not a name), mismatch content
// that is not what was listed, and unreachable a hub that is not there.
func upstreamFailures(t *testing.T) (invalid, mismatch, unreachable error) {
	t.Helper()
	ctx := context.Background()
	const sha = "0123456789abcdef0123456789abcdef01234567"
	oid, err := kit.GitBlobID(strings.NewReader("a"), 1)
	if err != nil {
		t.Fatal(err)
	}
	hub := func(id string) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.Contains(r.URL.Path, "/revision/"):
				_, _ = fmt.Fprintf(w, `{"id":%q,"sha":%q}`, id, sha)
			case strings.Contains(r.URL.Path, "/tree/"):
				_, _ = fmt.Fprintf(w, `[{"type":"file","path":"a.txt","size":1,"oid":%q}]`, oid)
			case strings.HasSuffix(r.URL.Path, "/refs"):
				_, _ = fmt.Fprintf(w, `{"branches":[{"name":"main","targetCommit":%q}],"tags":[]}`, sha)
			default:
				_, _ = io.WriteString(w, "b") // not the "a" the listing describes
			}
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}

	_, invalid = mirror.Prepare(ctx, &mirror.Upstream{Endpoint: hub("not a repository name")}, "acme/tiny", "main")
	if !errors.Is(invalid, registry.ErrInvalid) || !mirror.FromUpstream(invalid) {
		t.Fatalf("invalid = %v; want an ErrInvalid the upstream caused", invalid)
	}
	plan, err := mirror.Prepare(ctx, &mirror.Upstream{Endpoint: hub("acme/tiny")}, "acme/tiny", "main")
	if err != nil {
		t.Fatal(err)
	}
	reg, err := registry.Open(context.Background(), t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	if _, mismatch = plan.Execute(ctx, reg, 1, nil); !errors.Is(mismatch, blob.ErrMismatch) || !mirror.FromUpstream(mismatch) {
		t.Fatalf("mismatch = %v; want a blob.ErrMismatch the upstream caused", mismatch)
	}
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	if _, unreachable = mirror.Prepare(ctx, &mirror.Upstream{Endpoint: gone.URL}, "acme/tiny", "main"); !mirror.FromUpstream(unreachable) {
		t.Fatalf("unreachable = %v; want an upstream failure", unreachable)
	}
	return invalid, mismatch, unreachable
}

// Whose failure an error is is decided once (classify), and the status, the
// pull-through metric labels and the sync metric label all follow from it.
// Each kind of error has one row: its cause and everything derived.
func TestEveryFailureHasOneCause(t *testing.T) {
	t.Parallel()
	invalid, mismatch, unreachable := upstreamFailures(t)
	wrapped := func(err error) error { return fmt.Errorf("model.bin: %w", err) }
	local := errors.New("write /srv/registry/tmp/stage-1: no space left on device")
	tests := []struct {
		name    string
		err     error
		cause   cause
		status  int
		listing string // pullOutcome for a listing
		file    string // pullOutcome for a file fetch
		sync    string // syncOutcome(syncCause(err))
	}{
		{"the registry's disk", local, causeLocal, 500, outcomeLocal, outcomeLocal, outcomeLocal},
		{"marked as the registry's", errInternal{wrapped(registry.ErrEntryNotFound)}, causeLocal, 500, outcomeLocal, outcomeLocal, outcomeLocal},
		{"a deadline", context.DeadlineExceeded, causeLocal, 500, outcomeLocal, outcomeLocal, outcomeLocal},
		{"the client went away", wrapped(context.Canceled), causeCancelled, 499, outcomeCancelled, outcomeCancelled, outcomeLocal},
		{"the server is stopping", errShuttingDown, causeStopping, 503, outcomeCancelled, outcomeCancelled, outcomeLocal},
		{"too many fetches waiting", errPullBusy, causeBusy, 503, outcomeCancelled, outcomeCancelled, outcomeLocal},
		// The operator's bound on what is stored: refused before a job
		// starts, so no job ends with it, and no sync is ever refused.
		{"the registry is full", errRegistryFull{path: "model.bin", size: 10, limit: 5}, causeFull, 507, outcomeCancelled, outcomeCancelled, outcomeLocal},

		// The request's own doing. Work the registry does by itself has no
		// request to blame, so there they are its own failure, except a
		// listing for a repository created here, where the local "not
		// found" stands.
		{"an unknown repository", wrapped(registry.ErrRepoNotFound), causeRequest, 404, outcomeLocal, outcomeLocal, outcomeLocal},
		{"a repository created here", wrapped(registry.ErrLocalRepo), causeRequest, 409, outcomeNotFound, outcomeLocal, outcomeLocal},
		{"a name the registry does not accept, from the request", wrapped(registry.ErrInvalid), causeRequest, 400, outcomeLocal, outcomeLocal, outcomeLocal},
		{"an upload that does not match its digest", wrapped(blob.ErrMismatch), causeRequest, 400, outcomeLocal, outcomeLocal, outcomeLocal},
		{"a conflict", wrapped(registry.ErrConflict), causeRequest, 409, outcomeLocal, outcomeLocal, outcomeLocal},
		{"a size limit", errTooLarge{"too large"}, causeRequest, 413, outcomeLocal, outcomeLocal, outcomeLocal},

		// The upstream's doing.
		{"not found upstream", wrapped(mirror.ErrUpstreamNotFound), causeNotFound, 404, outcomeNotFound, outcomeUpstream, outcomeNotFound},
		{"the upstream cannot be reached", unreachable, causeUpstream, 502, outcomeUpstream, outcomeUpstream, outcomeUpstream},
		{"the upstream denies access", wrapped(mirror.ErrUpstreamAuth), causeUpstream, 502, outcomeUpstream, outcomeUpstream, outcomeUpstream},
		{"the upstream redirects somewhere not followed", mirror.ErrUnsafeUpstream, causeUpstream, 502, outcomeUpstream, outcomeUpstream, outcomeUpstream},
		{"the upstream lists a name the registry does not accept", invalid, causeUpstream, 502, outcomeUpstream, outcomeUpstream, outcomeUpstream},
		{"the upstream sends content that is not what it listed", mismatch, causeVerification, 502, outcomeUpstream, outcomeVerification, outcomeVerification},
		{"marked as the upstream's", errUpstream{mirror.ErrUpstreamNotFound}, causeUpstream, 502, outcomeUpstream, outcomeUpstream, outcomeUpstream},

		// Several failures at once (the refs of a sync check): the gravest
		// decides, wherever it is in the list.
		{"the upstream's, then the registry's", errors.Join(unreachable, local), causeLocal, 500, outcomeLocal, outcomeLocal, outcomeLocal},
		{"the registry's, then the upstream's", errors.Join(local, unreachable), causeLocal, 500, outcomeLocal, outcomeLocal, outcomeLocal},
		{"not found, then an upstream failure", errors.Join(mirror.ErrUpstreamNotFound, unreachable), causeUpstream, 502, outcomeUpstream, outcomeUpstream, outcomeUpstream},
		{"an upstream failure, then wrong content", errors.Join(unreachable, mismatch), causeVerification, 502, outcomeUpstream, outcomeVerification, outcomeVerification},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := classify(tc.err); got != tc.cause {
				t.Errorf("classify = %d, want %d", got, tc.cause)
			}
			if status, _ := statusFor(tc.err); status != tc.status {
				t.Errorf("status %d, want %d", status, tc.status)
			}
			if got := pullOutcome(tc.err, true); got != tc.listing {
				t.Errorf("as a listing's failure, counted as %q, want %q", got, tc.listing)
			}
			if got := pullOutcome(tc.err, false); got != tc.file {
				t.Errorf("as a file fetch's failure, counted as %q, want %q", got, tc.file)
			}
			if got := syncOutcome(syncCause(tc.err)); got != tc.sync {
				t.Errorf("as a sync check's failure, counted as %q, want %q", got, tc.sync)
			}
			// What a client of a sync check is answered: the registry's
			// own failure is a 500, anything else from the upstream a 502.
			if tc.sync != "" && tc.cause != causeStopping {
				want := http.StatusBadGateway
				if tc.sync == outcomeLocal {
					want = http.StatusInternalServerError
				}
				if status, _ := statusFor(syncAnswer(syncResult{err: tc.err})); status != want {
					t.Errorf("a sync check answered %d, want %d", status, want)
				}
			}
		})
	}
	if classify(nil) != causeNone || pullOutcome(nil, true) != outcomeSucceeded {
		t.Error("no error is a failure")
	}
}

// pullFailure decides what a failed fetch is reported as.
func TestPullFailureIsTheUpstreamsOnlyWhenTheUpstreamCausedIt(t *testing.T) {
	t.Parallel()
	local := errors.New("create staging file: open /srv/registry/tmp/stage-1: no space left on device")
	tests := []struct {
		name   string
		err    error
		status int
	}{
		{"the registry's disk", local, 500},
		{"the registry's database, even with a familiar error inside", fmt.Errorf("record file: %w", registry.ErrEntryNotFound), 500},
		{"upstream not found", mirror.ErrUpstreamNotFound, 502},
		{"upstream denied access", mirror.ErrUpstreamAuth, 502},
		{"the request was cancelled", context.Canceled, statusClientClosedRequest},
		{"too many fetches waiting", errPullBusy, 503},
		{"the registry is full", errRegistryFull{path: "model.bin", size: 10, limit: 5}, 507},
		{"the server is stopping", errShuttingDown, 503},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if status, _ := statusFor(pullFailure(tc.err, false)); status != tc.status {
				t.Fatalf("answered %d, want %d", status, tc.status)
			}
		})
	}

	// And what the client is shown of a local failure: nothing of it.
	logs := &strings.Builder{}
	s := &Server{log: slog.New(slog.NewTextHandler(logs, nil))}
	for name, write := range map[string]func(http.ResponseWriter, *http.Request, error){"registry API": s.fail, "Hugging Face": s.hfFail} {
		rec := httptest.NewRecorder()
		write(rec, httptest.NewRequest(http.MethodGet, "/acme/tiny/resolve/main/model.bin", nil), pullFailure(local, false))
		shown := rec.Body.String() + rec.Header().Get("X-Error-Message")
		if rec.Code != http.StatusInternalServerError || strings.Contains(shown, "/srv/registry") || strings.Contains(shown, "upstream") {
			t.Errorf("%s: status %d, shown %q", name, rec.Code, shown)
		}
	}
	if got := logs.String(); !strings.Contains(got, "/srv/registry/tmp/stage-1") || !strings.Contains(got, "level=ERROR") {
		t.Errorf("the local failure was not logged in full:\n%s", got)
	}
}

// How the client reached the server decides the links it is sent and
// whether its sign-in cookie is marked Secure.
func TestSchemeOfARequest(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		tls       bool
		forwarded string
		https     bool
	}{
		{"plain HTTP", false, "", false},
		{"TLS terminated here", true, "", true},
		{"TLS terminated by a proxy", false, "https", true},
		{"a proxy that spells it differently", false, "HTTPS", true},
		{"a proxy forwarding plain HTTP", false, "http", false},
		{"a header that is not a scheme", false, "yes", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := httptest.NewRequest(http.MethodGet, "http://registry.example:8080/", nil)
			if tc.tls {
				r.TLS = &tls.ConnectionState{}
			}
			if tc.forwarded != "" {
				r.Header.Set("X-Forwarded-Proto", tc.forwarded)
			}
			want := "http://registry.example:8080"
			if tc.https {
				want = "https://registry.example:8080"
			}
			if got := baseURL(r); got != want {
				t.Errorf("baseURL = %q, want %q", got, want)
			}
			c := sessionCookie(r, "secret", sessionLifetime)
			if c.Secure != tc.https {
				t.Errorf("cookie Secure = %v, want %v", c.Secure, tc.https)
			}
			if !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.MaxAge != 30*24*3600 {
				t.Errorf("cookie = %+v, want HttpOnly, SameSite=Strict, thirty days", c)
			}
			if gone := sessionCookie(r, "", 0); gone.MaxAge >= 0 || gone.Secure != tc.https {
				t.Errorf("sign-out cookie = %+v, want one that deletes itself", gone)
			}
		})
	}
}

// The answer to a deletion or a garbage collection that could not remove
// every file is a success with a warning, never a path from the server.
func TestAnswerFreedWarnsWithoutTheReason(t *testing.T) {
	t.Parallel()
	logs := &strings.Builder{}
	s := &Server{log: slog.New(slog.NewTextHandler(logs, nil))}
	res := registry.GCResult{Blobs: 3, Bytes: 4096}

	rec := httptest.NewRecorder()
	s.answerFreed(context.Background(), rec, res, nil, gcWarning)
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"blobs":3,"bytes":4096}` {
		t.Fatalf("a clean run: status %d body %s; want the result alone, as before", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	failure := fmt.Errorf("%w: remove blob abc: unlink /srv/registry/blobs/sha256/ab/abc: permission denied", registry.ErrBlobsNotFreed)
	s.answerFreed(context.Background(), rec, res, failure, gcWarning)
	var out struct {
		Blobs   int    `json:"blobs"`
		Bytes   int64  `json:"bytes"`
		Warning string `json:"warning"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK || out.Blobs != 3 || out.Bytes != 4096 || out.Warning != gcWarning {
		t.Fatalf("status %d, %+v; want the result with the warning", rec.Code, out)
	}
	if strings.Contains(rec.Body.String(), "/srv/registry") {
		t.Fatalf("the answer carries a server path: %s", rec.Body.String())
	}
	if got := logs.String(); !strings.Contains(got, "permission denied") || !strings.Contains(got, "level=WARN") {
		t.Fatalf("the reason was not logged:\n%s", got)
	}
}

// Every file that could not be removed gets a log line of its own, and a
// garbage collection that removed nothing because storage refused is still
// one that took place: it answers with the warning, as it did when the
// count included the files it had only forgotten.
func TestFilesThatCouldNotBeRemovedAreEachLogged(t *testing.T) {
	t.Parallel()
	logs := &strings.Builder{}
	s := &Server{log: slog.New(slog.NewTextHandler(logs, nil))}
	stuck := &registry.NotFreedError{Stuck: 2, Failures: []error{
		errors.New("remove blob aaaa: permission denied"),
		errors.New("remove blob bbbb: permission denied"),
	}}
	rec := httptest.NewRecorder()
	s.answerFreed(context.Background(), rec, registry.GCResult{}, stuck, gcWarning)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"blobs":0`) || !strings.Contains(rec.Body.String(), `"warning"`) {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	got := logs.String()
	if strings.Count(got, "level=WARN") != 2 || !strings.Contains(got, "aaaa") || !strings.Contains(got, "bbbb") {
		t.Fatalf("want one warning for each file:\n%s", got)
	}

	dbOnly := &registry.NotFreedError{Failures: []error{errors.New("forget blob aaaa: database is locked")}}
	cases := []struct {
		name string
		res  registry.GCResult
		err  error
		want bool
	}{
		{"some removed, some stuck", registry.GCResult{Blobs: 1, Bytes: 10}, stuck, true},
		{"none removed, some stuck", registry.GCResult{}, stuck, true},
		{"some removed, the database failed for others", registry.GCResult{Blobs: 1, Bytes: 10}, dbOnly, true},
		{"none removed, and only the database failed", registry.GCResult{}, dbOnly, false},
		{"the candidates could not be listed", registry.GCResult{}, errors.New("database is locked"), false},
	}
	for _, tc := range cases {
		if got := collected(tc.res, tc.err); got != tc.want {
			t.Errorf("%s: collected = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// waitFor polls until ok, which looks at the coordinator under its lock.
func waitFor(t *testing.T, p *puller, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		p.mu.Lock()
		done := ok()
		p.mu.Unlock()
		if done {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("never happened: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// withToken is ctx as a request's that presented a token, which may start
// a fetch in any slot (slotPool).
func withToken(ctx context.Context) context.Context {
	return context.WithValue(ctx, identityKey{}, registry.Token{Name: "ci", Role: registry.RoleRead})
}

// fillFileSlots starts as many held file fetches as may run at once.
func fillFileSlots(t *testing.T, p *puller) (release func()) {
	t.Helper()
	hold := make(chan struct{})
	var wg sync.WaitGroup
	for i := range defaultPullConcurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = p.share(withToken(context.Background()), fmt.Sprintf("file-%d", i), func(context.Context) error { <-hold; return nil })
		}()
	}
	waitFor(t, p, "every file slot taken", func() bool { held, _ := p.slots.inUse(); return held == defaultPullConcurrency && p.waiting == 0 })
	return func() { close(hold); wg.Wait() }
}

// A revision listing is one small request. It must not wait for a file
// fetch, which can run for hours, to give up its slot.
func TestListingsDoNotWaitBehindFileFetches(t *testing.T) {
	t.Parallel()
	p := newPuller(nil, nil, nil, 0, slog.New(slog.DiscardHandler))
	release := fillFileSlots(t, p)
	defer release()

	// A fifth file fetch waits.
	fifth := make(chan error, 1)
	go func() {
		err := p.share(context.Background(), "file-waiting", func(context.Context) error { return nil })
		fifth <- err
	}()
	waitFor(t, p, "the fifth fetch queued", func() bool { return p.waiting == 1 })

	// A listing does not.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ran := false
	if _, err := p.shareListing(ctx, "acme/other@main", func(context.Context) (string, error) { ran = true; return "", nil }); err != nil || !ran {
		t.Fatalf("a listing with every file slot busy: ran %v, %v", ran, err)
	}
	select {
	case err := <-fifth:
		t.Fatalf("the fifth file fetch ran while four were in flight (%v)", err)
	default:
	}
}

// The time a job is allowed starts when it gets its slot. Time spent
// queued behind other jobs is not taken out of it.
func TestJobTimeoutStartsWhenTheJobDoes(t *testing.T) {
	t.Parallel()
	p := newPuller(nil, nil, nil, 0, slog.New(slog.DiscardHandler))
	release := fillFileSlots(t, p)

	const queuedFor = 400 * time.Millisecond
	var allowed time.Duration
	finished := make(chan error, 1)
	go func() {
		err := p.share(context.Background(), "queued", func(ctx context.Context) error {
			deadline, _ := ctx.Deadline()
			allowed = time.Until(deadline)
			return nil
		})
		finished <- err
	}()
	waitFor(t, p, "the job queued", func() bool { return p.waiting == 1 })
	time.Sleep(queuedFor)
	release()
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	if short := defaultPullTimeout - allowed; short > queuedFor/2 {
		t.Fatalf("the job was allowed %s less than the full time, after waiting %s for a slot", short, queuedFor)
	}
}

// Stopping the coordinator cancels what is running, waits for it, and
// refuses what comes after.
func TestPullerStopsItsJobs(t *testing.T) {
	t.Parallel()
	lifetime, stop := context.WithCancel(context.Background())
	p := newPuller(nil, nil, nil, 0, slog.New(slog.DiscardHandler))
	p.ctx = lifetime

	// One job running, one queued behind full slots.
	results := make(chan error, defaultPullConcurrency+1)
	for i := range defaultPullConcurrency + 1 {
		go func() {
			err := p.share(withToken(context.Background()), fmt.Sprintf("job-%d", i), func(ctx context.Context) error {
				<-ctx.Done()
				time.Sleep(50 * time.Millisecond) // slow to notice
				return fmt.Errorf("write blob: %w", ctx.Err())
			})
			results <- err
		}()
	}
	waitFor(t, p, "four running and one queued", func() bool { return p.running == defaultPullConcurrency+1 && p.waiting == 1 })

	// With nothing cancelled, wait gives up at its deadline and says so.
	short, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := p.wait(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("wait with jobs still running: %v", err)
	}

	stop()
	if err := p.wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	jobs, waiting := p.running, p.waiting
	p.mu.Unlock()
	if held, _ := p.slots.inUse(); jobs != 0 || waiting != 0 || held != 0 {
		t.Fatalf("after wait returned: %d jobs, %d waiting, %d slots held", jobs, waiting, held)
	}
	for range defaultPullConcurrency + 1 {
		if err := <-results; !errors.Is(err, errShuttingDown) {
			t.Errorf("a caller waiting on a stopped job got %v, want errShuttingDown", err)
		}
	}
	// Nothing starts afterwards.
	started := false
	if err := p.share(context.Background(), "late", func(context.Context) error { started = true; return nil }); !errors.Is(err, errShuttingDown) || started {
		t.Fatalf("a job after the stop: started %v, %v", started, err)
	}
	if _, err := p.shareListing(context.Background(), "late@main", func(context.Context) (string, error) { started = true; return "", nil }); !errors.Is(err, errShuttingDown) || started {
		t.Fatalf("a listing after the stop: started %v, %v", started, err)
	}
}

// A request for a blob's existence that fails has no body to say why, so
// the log must.
func TestStatBlobLogsWhenItFails(t *testing.T) {
	t.Parallel()
	reg, err := registry.Open(context.Background(), t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	logs := &strings.Builder{}
	s := &Server{reg: reg, log: slog.New(slog.NewTextHandler(logs, nil))}
	_ = reg.Close() // every query fails from here on

	digest := strings.Repeat("a", 64)
	req := httptest.NewRequest(http.MethodHead, "/api/v1/blobs/"+digest, nil)
	req.SetPathValue("sha256", digest)
	rec := httptest.NewRecorder()
	s.apiStatBlob(rec, req)
	if body, _ := io.ReadAll(rec.Body); rec.Code != http.StatusInternalServerError || len(body) != 0 {
		t.Fatalf("status %d body %q, want a bare 500", rec.Code, body)
	}
	if got := logs.String(); !strings.Contains(got, "level=ERROR") || !strings.Contains(got, "/api/v1/blobs/"+digest) {
		t.Fatalf("a 500 with nothing in the log:\n%s", got)
	}
}
