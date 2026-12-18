// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package mirror

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/model-delivery/registry/internal/blob"
	"github.com/model-delivery/registry/internal/kit"
	"github.com/model-delivery/registry/internal/registry"
)

// testClock is a clock a test moves by hand.
type testClock struct {
	mu sync.Mutex
	at time.Time
}

func newTestClock() *testClock { return &testClock{at: time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)} }

func (c *testClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

// seenHub is a hub whose behaviour a test sets with a switch, and which
// records every request it receives with the Authorization it carried.
type seenHub struct {
	*hub
	// mode is what it does: "" serves, "absent" answers 404 for everything,
	// "down" answers 503, "denied" answers 401, "no-main" has the repository
	// but not the branch main, "files-down" serves the listing and answers
	// 502 for files.
	mode atomic.Value
	mu   sync.Mutex
	seen []seenRequest
}

type seenRequest struct{ path, auth string }

func newSeenHub(t *testing.T, files map[string]string) *seenHub {
	t.Helper()
	h := &seenHub{hub: newHub(t, files)}
	h.mode.Store("")
	h.wrap = func(w http.ResponseWriter, r *http.Request) bool {
		h.mu.Lock()
		h.seen = append(h.seen, seenRequest{path: r.URL.Path, auth: r.Header.Get("Authorization")})
		h.mu.Unlock()
		switch h.mode.Load().(string) {
		case "stopped":
			// Unreachable: the connection is dropped unanswered. The hub
			// is not closed, which would free its port for another test's
			// server to be given while this one is still asked.
			if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
				_ = conn.Close()
			}
		case "absent":
			w.Header().Set("X-Error-Code", "RepoNotFound")
			http.NotFound(w, r)
		case "down":
			http.Error(w, "down for maintenance", http.StatusServiceUnavailable)
		case "denied":
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		case "no-main":
			if !strings.HasSuffix(r.URL.Path, "/revision/main") {
				return false
			}
			w.Header().Set("X-Error-Code", "RevisionNotFound")
			http.Error(w, "no such revision", http.StatusNotFound)
		case "files-down":
			if !strings.Contains(r.URL.Path, "/resolve/") {
				return false
			}
			http.Error(w, "storage is down", http.StatusBadGateway)
		default:
			return false
		}
		return true
	}
	return h
}

func (h *seenHub) set(mode string) { h.mode.Store(mode) }

func (h *seenHub) requests() []seenRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]seenRequest(nil), h.seen...)
}

// upstreams makes the list of hubs, in order, each with the given token,
// waiting no time between reconnections.
func upstreams(t *testing.T, clock *testClock, urls []string, tokens []string) *Upstreams {
	t.Helper()
	list := make([]*Upstream, len(urls))
	for i, u := range urls {
		list[i] = &Upstream{Endpoint: u, retryWait: time.Nanosecond}
		if i < len(tokens) {
			list[i].Token = tokens[i]
		}
	}
	var now func() time.Time
	if clock != nil {
		now = clock.now
	}
	set, err := NewUpstreams(list, now, nil)
	if err != nil {
		t.Fatal(err)
	}
	return set
}

var tinyFiles = map[string]string{"config.json": `{"a":1}`, "model.bin": "weights"}

func copyFiles() map[string]string {
	out := map[string]string{}
	for k, v := range tinyFiles {
		out[k] = v
	}
	return out
}

// For each way the first upstream can fail to have a revision, the second
// one answers; and when neither has it, the error is the most useful one.
func TestPrepareAsksTheUpstreamsInOrder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tests := []struct {
		name         string
		first, other string // the hubs' modes; "stopped" closes the first
		wantFrom     int
		// For a failure: what errors.Is must find, and what it must not.
		wantIs, wantNot error
	}{
		{name: "the first has it", wantFrom: 1},
		{name: "the first does not have the repository", first: "absent", wantFrom: 2},
		{name: "the first is down", first: "down", wantFrom: 2},
		{name: "the first cannot be reached", first: "stopped", wantFrom: 2},
		{name: "the first refuses access", first: "denied", wantFrom: 2},
		{name: "neither has it", first: "absent", other: "absent", wantIs: ErrUpstreamNotFound},
		{name: "both are down", first: "down", other: "down", wantNot: ErrUpstreamNotFound},
		{name: "one is down and the other does not have it", first: "down", other: "absent", wantNot: ErrUpstreamNotFound},
		{name: "one refuses access and the other does not have it", first: "denied", other: "absent", wantIs: ErrUpstreamAuth, wantNot: ErrUpstreamNotFound},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			first, second := newSeenHub(t, copyFiles()), newSeenHub(t, copyFiles())
			first.set(tc.first)
			second.set(tc.other)
			set := upstreams(t, nil, []string{first.URL, second.URL}, []string{"token-one", "token-two"})
			plan, err := PrepareFrom(ctx, set, "acme/tiny", "main")
			if tc.wantFrom != 0 {
				if err != nil {
					t.Fatal(err)
				}
				if plan.UpstreamPosition() != tc.wantFrom || plan.Info.SHA != hubSHA {
					t.Fatalf("listed by upstream %d (%s), want %d", plan.UpstreamPosition(), plan.Info.SHA, tc.wantFrom)
				}
				return
			}
			var none *NoUpstreamError
			if !errors.As(err, &none) || len(none.Attempts) != 2 || !FromUpstream(err) {
				t.Fatalf("got %v, want a NoUpstreamError over both upstreams, attributed to the upstream", err)
			}
			if tc.wantIs != nil && !errors.Is(err, tc.wantIs) {
				t.Fatalf("errors.Is(%v, %v) = false", err, tc.wantIs)
			}
			if tc.wantNot != nil && errors.Is(err, tc.wantNot) {
				t.Fatalf("errors.Is(%v, %v) = true", err, tc.wantNot)
			}
			msg := err.Error()
			for _, want := range []string{"upstream 1 (", "upstream 2 (", "acme/tiny@main"} {
				if !strings.Contains(msg, want) {
					t.Fatalf("the message %q does not mention %q", msg, want)
				}
			}
			if strings.Contains(msg, "token-") || strings.Contains(msg, "maintenance") {
				t.Fatalf("the message carries a token or an upstream's body: %q", msg)
			}
		})
	}
}

// The first upstream that has the repository is authoritative for its
// names: one that has the repository and not the branch settles it, and
// the next is not asked. For a revision id, the next one is.
func TestNamesFollowTheFirstUpstreamThatHasTheRepository(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	first, second := newSeenHub(t, copyFiles()), newSeenHub(t, copyFiles())
	first.set("no-main")
	set := upstreams(t, nil, []string{first.URL, second.URL}, nil)

	_, err := PrepareFrom(ctx, set, "acme/tiny", "main")
	if !errors.Is(err, ErrUpstreamNotFound) {
		t.Fatalf("got %v, want not found", err)
	}
	if n := len(second.requests()); n != 0 {
		t.Fatalf("the second upstream was asked for a name the first is authoritative for (%d requests)", n)
	}

	// The first has the repository and does not know this revision id: the
	// second is asked, and has it.
	first.wrap = func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/revision/"+hubSHA) {
			w.Header().Set("X-Error-Code", "RevisionNotFound")
			http.Error(w, "no such revision", http.StatusNotFound)
			return true
		}
		return false
	}
	plan, err := PrepareFrom(ctx, set, "acme/tiny", hubSHA)
	if err != nil || plan.UpstreamPosition() != 2 {
		t.Fatalf("a revision id the first does not have: %+v, %v; want it from the second", plan, err)
	}
}

// With one upstream configured, its errors are its own, and it is asked
// every time however often it fails: the breaker never opens.
func TestOneUpstreamIsAskedEveryTime(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := newSeenHub(t, copyFiles())
	h.set("down")
	set := upstreams(t, newTestClock(), []string{h.URL}, nil)
	for range breakerThreshold + 2 {
		_, err := PrepareFrom(ctx, set, "acme/tiny", "main")
		if errors.As(err, new(*NoUpstreamError)) || !strings.Contains(err.Error(), "503") {
			t.Fatalf("got %v, want the upstream's own error", err)
		}
	}
	if n := len(h.requests()); n != breakerThreshold+2 {
		t.Fatalf("the upstream was asked %d times, want every time", n)
	}
	if st := set.Status()[0]; st.Breaker != BreakerClosed || st.LastFailureCause != CauseUnavailable {
		t.Fatalf("status = %+v", st)
	}
}

// An upstream that keeps failing is skipped for a while, then tried by one
// request, whose outcome closes or reopens the breaker.
func TestBreakerOpensStaysOpenAndHalfOpens(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	clock := newTestClock()
	first, second := newSeenHub(t, copyFiles()), newSeenHub(t, copyFiles())
	first.set("down")
	set := upstreams(t, clock, []string{first.URL, second.URL}, nil)
	prepare := func() {
		t.Helper()
		plan, err := PrepareFrom(ctx, set, "acme/tiny", "main")
		if err != nil || plan.UpstreamPosition() != 2 {
			t.Fatalf("prepare: %+v, %v; want the second upstream to answer", plan, err)
		}
	}
	asked := func() int { return len(first.requests()) }

	for range breakerThreshold {
		prepare()
	}
	if asked() != breakerThreshold || set.Status()[0].Breaker != BreakerOpen {
		t.Fatalf("after %d failures: asked %d times, breaker %s", breakerThreshold, asked(), set.Status()[0].Breaker)
	}
	// Open: skipped, however many requests come.
	for range 5 {
		prepare()
	}
	clock.advance(breakerCooldown - time.Second)
	prepare()
	if asked() != breakerThreshold {
		t.Fatalf("an open breaker let %d requests through", asked()-breakerThreshold)
	}
	// Its time is up: half-open, and one request tries it. It is still
	// down, so the breaker opens again at once.
	clock.advance(time.Second)
	if st := set.Status()[0].Breaker; st != BreakerHalfOpen {
		t.Fatalf("breaker = %s, want half-open", st)
	}
	prepare()
	if asked() != breakerThreshold+1 || set.Status()[0].Breaker != BreakerOpen {
		t.Fatalf("half-open: asked %d times, breaker %s", asked(), set.Status()[0].Breaker)
	}
	prepare()
	if asked() != breakerThreshold+1 {
		t.Fatal("a reopened breaker let a request through")
	}
	// Back up: the next request after the cooldown tries it, it answers,
	// and it is the first upstream again.
	first.set("")
	clock.advance(breakerCooldown)
	plan, err := PrepareFrom(ctx, set, "acme/tiny", "main")
	if err != nil || plan.UpstreamPosition() != 1 {
		t.Fatalf("after recovery: %+v, %v", plan, err)
	}
	st := set.Status()[0]
	if st.Breaker != BreakerClosed || st.LastSuccess != clock.now() || st.LastFailureReason != "it answered 503" {
		t.Fatalf("status after recovery = %+v", st)
	}
}

// Every upstream skipped by its breaker: the request is answered at once
// with an upstream failure, not "not found".
func TestEveryUpstreamSkipped(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	first, second := newSeenHub(t, copyFiles()), newSeenHub(t, copyFiles())
	first.set("down")
	second.set("down")
	set := upstreams(t, newTestClock(), []string{first.URL, second.URL}, nil)
	for range breakerThreshold {
		_, _ = PrepareFrom(ctx, set, "acme/tiny", "main")
	}
	_, err := PrepareFrom(ctx, set, "acme/tiny", "main")
	if errors.Is(err, ErrUpstreamNotFound) || !FromUpstream(err) || !strings.Contains(err.Error(), "skipped") {
		t.Fatalf("got %v", err)
	}
	if n := len(first.requests()) + len(second.requests()); n != 2*breakerThreshold {
		t.Fatalf("%d requests, want none after the breakers opened", n)
	}
}

// A file the upstream that gave the listing cannot send comes from the next
// one, for the same revision id, verified against the same digest.
func TestFileFetchFallsBackToTheNextUpstream(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	first, second := newSeenHub(t, copyFiles()), newSeenHub(t, copyFiles())
	set := upstreams(t, nil, []string{first.URL, second.URL}, nil)
	plan, err := PrepareFrom(ctx, set, "acme/tiny", "main")
	if err != nil || plan.UpstreamPosition() != 1 {
		t.Fatalf("prepare: %v", err)
	}
	first.set("files-down")
	reg := openRegistry(t)
	res, err := plan.Execute(ctx, reg, 1, nil)
	if err != nil || res.Files != len(tinyFiles) {
		t.Fatalf("mirror: %+v, %v", res, err)
	}
	c, err := reg.Resolve(ctx, "acme/tiny", "main")
	if err != nil || c.Upstream != first.URL {
		t.Fatalf("the revision's upstream is %q (%v), want the one that gave the listing, %s", c.Upstream, err, first.URL)
	}
	files, err := reg.Files(ctx, c)
	if err != nil || len(files) != len(tinyFiles) {
		t.Fatalf("files: %+v, %v", files, err)
	}
	for _, f := range files {
		if f.SHA256 != kit.SHA256Hex(tinyFiles[f.Path]) {
			t.Fatalf("%s stored as %s", f.Path, f.SHA256)
		}
	}
}

// A second upstream that sends other bytes under the same revision id is
// caught by verification, and nothing is recorded.
func TestOtherBytesFromAnotherUpstreamAreRefused(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	first := newSeenHub(t, copyFiles())
	altered := copyFiles()
	altered["model.bin"] = "WEIGHTS"
	second := newSeenHub(t, altered)
	set := upstreams(t, nil, []string{first.URL, second.URL}, nil)
	plan, err := PrepareFrom(ctx, set, "acme/tiny", "main")
	if err != nil {
		t.Fatal(err)
	}
	first.set("files-down")
	reg := openRegistry(t)
	if _, err := plan.Execute(ctx, reg, 1, nil); !errors.Is(err, blob.ErrMismatch) || !FromUpstream(err) {
		t.Fatalf("got %v, want a verification failure", err)
	}
	if _, err := reg.GetRepo(ctx, "acme/tiny"); !errors.Is(err, registry.ErrRepoNotFound) {
		t.Fatalf("something was recorded: %v", err)
	}
}

// A pending file of a revision recorded from the second upstream is fetched
// from that upstream first, and from the first when it fails.
func TestPendingFileStartsWithTheUpstreamOfTheListing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	first, second := newSeenHub(t, copyFiles()), newSeenHub(t, copyFiles())
	first.set("absent")
	set := upstreams(t, nil, []string{first.URL, second.URL}, nil)
	plan, err := PrepareFrom(ctx, set, "acme/tiny", "main")
	if err != nil || plan.UpstreamPosition() != 2 {
		t.Fatalf("prepare: %+v, %v", plan, err)
	}
	reg := openRegistry(t)
	c, err := plan.RecordLazy(ctx, reg)
	if err != nil || c.Upstream != second.URL {
		t.Fatalf("record: %+v, %v", c, err)
	}
	before := len(first.requests())
	files, err := reg.Files(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := FetchFileFrom(ctx, set, reg, c, files[0], nil); err != nil {
		t.Fatal(err)
	}
	if len(first.requests()) != before {
		t.Fatal("the first upstream was asked for a file the listing's upstream had")
	}
	// The listing's upstream goes down; the first one is back and has it.
	second.set("down")
	first.set("")
	if _, err := FetchFileFrom(ctx, set, reg, c, files[1], nil); err != nil {
		t.Fatal(err)
	}
	if n, err := reg.PendingCount(ctx, c); err != nil || n != 0 {
		t.Fatalf("%d files still pending (%v)", n, err)
	}
}

// A followed download (one clients are sent while it arrives) whose first
// upstream fails before sending a byte comes from the next one, through the
// same tail.
func TestFollowedFetchFallsBackBeforeTheFirstByte(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	first, second := newSeenHub(t, copyFiles()), newSeenHub(t, copyFiles())
	set := upstreams(t, nil, []string{first.URL, second.URL}, nil)
	plan, err := PrepareFrom(ctx, set, "acme/tiny", "main")
	if err != nil {
		t.Fatal(err)
	}
	reg := openRegistry(t)
	c, err := plan.RecordLazy(ctx, reg)
	if err != nil {
		t.Fatal(err)
	}
	first.set("stopped")
	files, err := reg.Files(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	tail := blob.NewTail()
	downloaded, err := FetchFileFrom(ctx, set, reg, c, files[0], tail)
	if err != nil || !downloaded {
		t.Fatalf("fetch: %v, %v", downloaded, err)
	}
	if leaked := tail.End(); leaked {
		t.Fatal("the tail reports unverified bytes")
	}
}

// Each upstream's token goes to that upstream and nowhere else: not to the
// next upstream when the first does not have the repository, not along a
// redirect from the first to the second's host, and not along a pagination
// link from the first to the second's host.
func TestEachTokenStaysWithItsUpstream(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const one, two = "Bearer token-for-one", "Bearer token-for-two"

	// A client that reaches the second hub under a public-looking name, so
	// the guard against local addresses does not stop the hop first: what is
	// tested is the token rule alone.
	viaName := func(name string, h *seenHub) *http.Client {
		addr := strings.TrimPrefix(h.URL, "http://")
		return &http.Client{Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, a string) (net.Conn, error) {
				if a == name+":80" {
					a = addr
				}
				return (&net.Dialer{}).DialContext(ctx, network, a)
			},
		}}
	}
	check := func(t *testing.T, first, second *seenHub) {
		t.Helper()
		for _, r := range first.requests() {
			if r.auth != one {
				t.Fatalf("the first upstream got Authorization %q at %s", r.auth, r.path)
			}
		}
		for _, r := range second.requests() {
			if r.auth == one {
				t.Fatalf("the second upstream got the first's token at %s", r.path)
			}
		}
	}

	t.Run("falling back to the next upstream", func(t *testing.T) {
		t.Parallel()
		first, second := newSeenHub(t, copyFiles()), newSeenHub(t, copyFiles())
		first.set("absent")
		set := upstreams(t, nil, []string{first.URL, second.URL}, []string{"token-for-one", "token-for-two"})
		plan, err := PrepareFrom(ctx, set, "acme/tiny", "main")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := plan.Execute(ctx, openRegistry(t), 1, nil); err != nil {
			t.Fatal(err)
		}
		check(t, first, second)
		for _, r := range second.requests() {
			if r.auth != two {
				t.Fatalf("the second upstream got Authorization %q at %s", r.auth, r.path)
			}
		}
	})

	t.Run("a redirect from the first to the second's host", func(t *testing.T) {
		t.Parallel()
		first, second := newSeenHub(t, copyFiles()), newSeenHub(t, copyFiles())
		inner := first.wrap
		first.wrap = func(w http.ResponseWriter, r *http.Request) bool {
			if strings.HasSuffix(r.URL.Path, "/config.json") {
				inner(w, r) // recorded
				http.Redirect(w, r, "http://second.example"+r.URL.Path, http.StatusFound)
				return true
			}
			return inner(w, r)
		}
		client := viaName("second.example", second)
		list := []*Upstream{
			{Endpoint: first.URL, Token: "token-for-one", Client: client, retryWait: time.Nanosecond},
			{Endpoint: "http://second.example", Token: "token-for-two", Client: client, retryWait: time.Nanosecond},
		}
		set, err := NewUpstreams(list, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := PrepareFrom(ctx, set, "acme/tiny", "main")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := plan.Execute(ctx, openRegistry(t), 1, nil); err != nil {
			t.Fatal(err)
		}
		check(t, first, second)
		var followed bool
		for _, r := range second.requests() {
			followed = followed || (strings.HasSuffix(r.path, "/config.json") && r.auth == "")
		}
		if !followed {
			t.Fatalf("the redirect was not followed without a token: %+v", second.requests())
		}
	})

	t.Run("a pagination link from the first to the second's host", func(t *testing.T) {
		t.Parallel()
		first, second := newSeenHub(t, copyFiles()), newSeenHub(t, copyFiles())
		inner := first.wrap
		first.wrap = func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path == treePath {
				inner(w, r)
				w.Header().Set("Link", `<http://second.example`+treePath+`?cursor=2>; rel="next"`)
				writeJSON(w, first.listing()[:1])
				return true
			}
			return inner(w, r)
		}
		client := viaName("second.example", second)
		list := []*Upstream{
			{Endpoint: first.URL, Token: "token-for-one", Client: client},
			{Endpoint: "http://second.example", Token: "token-for-two", Client: client},
		}
		set, err := NewUpstreams(list, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		// The first upstream's listing is refused as unsafe, and the second
		// upstream, asked in its own right, answers with its own token.
		plan, err := PrepareFrom(ctx, set, "acme/tiny", "main")
		if err != nil || plan.UpstreamPosition() != 2 {
			t.Fatalf("prepare: %+v, %v", plan, err)
		}
		check(t, first, second)
		for _, r := range second.requests() {
			if r.auth != two {
				t.Fatalf("the second upstream got Authorization %q at %s", r.auth, r.path)
			}
		}
		if st := set.Status()[0]; st.LastFailureCause != CauseUnsafe {
			t.Fatalf("the first upstream's status = %+v", st)
		}
	})
}

// The guard against local addresses holds for every upstream: each
// configured upstream's own address is allowed for itself, and is a local
// address like any other to a redirect from another upstream.
func TestRedirectToALocalAddressIsRefusedForEachUpstream(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	first, second := newSeenHub(t, copyFiles()), newSeenHub(t, copyFiles())
	// The second's address, as the first redirects to it.
	inner := second.wrap
	second.wrap = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/internal" {
			inner(w, r)
			_, _ = io.WriteString(w, "an internal page")
			return true
		}
		return inner(w, r)
	}
	firstInner := first.wrap
	first.wrap = func(w http.ResponseWriter, r *http.Request) bool {
		if strings.Contains(r.URL.Path, "/resolve/") {
			firstInner(w, r)
			http.Redirect(w, r, second.URL+"/internal", http.StatusFound)
			return true
		}
		return firstInner(w, r)
	}
	// The default client: the one the server uses.
	set := upstreams(t, nil, []string{first.URL, second.URL}, []string{"token-for-one"})
	plan, err := PrepareFrom(ctx, set, "acme/tiny", "main")
	if err != nil || plan.UpstreamPosition() != 1 {
		t.Fatalf("prepare: %v", err)
	}
	// Every file comes from the second upstream, asked in its own right.
	if _, err := plan.Execute(ctx, openRegistry(t), 1, nil); err != nil {
		t.Fatal(err)
	}
	for _, r := range second.requests() {
		if r.path == "/internal" {
			t.Fatal("the first upstream's redirect to the second's address was followed")
		}
	}
	if st := set.Status()[0]; st.LastFailureCause != CauseUnsafe {
		t.Fatalf("the first upstream's status = %+v", st)
	}
}

// The branches and tags are taken whole from the first upstream that has
// the repository.
func TestRefsComeFromTheFirstUpstreamThatHasTheRepository(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	first, second := newSeenHub(t, copyFiles()), newSeenHub(t, copyFiles())
	second.wrap = func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/refs") {
			_, _ = io.WriteString(w, `{"branches":[{"name":"main","targetCommit":"`+hubSHA+`"}],"tags":[]}`)
			return true
		}
		return false
	}
	first.set("absent")
	set := upstreams(t, nil, []string{first.URL, second.URL}, nil)
	listing, err := ListRefsFrom(ctx, set, "acme/tiny", nil)
	if err != nil || listing.From != 2 || len(listing.Refs) != 1 || listing.Refs[0].SHA != hubSHA {
		t.Fatalf("listing = %+v, %v", listing, err)
	}
}

// What can be configured.
func TestNewUpstreams(t *testing.T) {
	t.Parallel()
	ups := func(urls ...string) []*Upstream {
		out := make([]*Upstream, len(urls))
		for i, u := range urls {
			out[i] = &Upstream{Endpoint: u}
		}
		return out
	}
	tests := []struct {
		name    string
		list    []*Upstream
		wantErr string
	}{
		{"one", ups("https://huggingface.co"), ""},
		{"several", ups("https://a.example", "http://b.example:8080/prefix"), ""},
		{"none", nil, "no upstream"},
		{"too many", ups("https://1.example", "https://2.example", "https://3.example", "https://4.example",
			"https://5.example", "https://6.example", "https://7.example", "https://8.example", "https://9.example"), "at most 8"},
		{"one that is not a URL is taken as it always was", ups("huggingface.co"), ""},
		{"not a URL", ups("https://a.example", "huggingface.co"), "upstream 2, \"huggingface.co\", is not an http or https URL"},
		{"another scheme", ups("ftp://a.example", "https://b.example"), "not an http or https URL"},
		{"listed twice", ups("https://a.example", "https://a.example/"), "upstream 2 is upstream 1 again"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			set, err := NewUpstreams(tc.list, nil, nil)
			if tc.wantErr == "" {
				if err != nil || set.Len() != len(tc.list) {
					t.Fatalf("got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got %v, want an error mentioning %q", err, tc.wantErr)
			}
		})
	}
}

// A token supplied for one request replaces the first upstream's own and
// goes nowhere else; what is remembered about each upstream is shared.
func TestWithFirstToken(t *testing.T) {
	t.Parallel()
	set := upstreams(t, nil, []string{"https://a.example", "https://b.example"}, []string{"configured-one", "configured-two"})
	req := set.WithFirstToken("supplied")
	if req.members[0].up.Token != "supplied" || req.members[1].up.Token != "configured-two" {
		t.Fatalf("tokens = %q, %q", req.members[0].up.Token, req.members[1].up.Token)
	}
	if set.members[0].up.Token != "configured-one" {
		t.Fatal("the configured list was changed")
	}
	if req.members[0].h != set.members[0].h {
		t.Fatal("the request's list does not share what is remembered")
	}
	if got := set.Status(); got[0].URL != "https://a.example" || !got[0].Token || got[1].Position != 2 {
		t.Fatalf("status = %+v", got)
	}
	if strings.Contains(Redacted("https://user:secret@a.example"), "secret") {
		t.Fatal("a password in an address is shown")
	}
}

// A revision names its upstream with any password masked, and one recorded
// by an earlier version names it as configured; both find their upstream.
func TestPositionOfAnAddressWithAPassword(t *testing.T) {
	t.Parallel()
	set := upstreams(t, nil, []string{"https://a.example", "https://svc:s3cr3t@b.example/"}, nil)
	for addr, want := range map[string]int{
		"https://a.example":            1,
		"https://svc:xxxxx@b.example":  2, // as recorded now
		"https://svc:s3cr3t@b.example": 2, // as an earlier version recorded it
		"https://svc:other@b.example":  2, // masked, the passwords are not told apart
		"https://c.example":            0,
		"":                             0,
	} {
		if got := set.Position(addr); got != want {
			t.Errorf("Position(%q) = %d, want %d", addr, got, want)
		}
	}
}

// Progress counts what is read from the upstream and says when the whole
// file has arrived; a file already stored reads nothing.
func TestFetchFileWatchedFollowsTheDownload(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	hub := newSeenHub(t, copyFiles())
	set := upstreams(t, nil, []string{hub.URL}, nil)
	plan, err := PrepareFrom(ctx, set, "acme/tiny", "main")
	if err != nil {
		t.Fatal(err)
	}
	reg := openRegistry(t)
	c, err := plan.RecordLazy(ctx, reg)
	if err != nil {
		t.Fatal(err)
	}
	files, err := reg.Files(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	var none *Progress
	if none.Read() != 0 || none.Done() {
		t.Fatal("a nil Progress follows something")
	}
	p := &Progress{}
	if downloaded, err := FetchFileWatched(ctx, set, reg, c, files[0], nil, p); err != nil || !downloaded {
		t.Fatalf("fetch: %v, %v", downloaded, err)
	}
	if p.Read() != files[0].Size || !p.Done() {
		t.Fatalf("read %d of %d bytes, done %v", p.Read(), files[0].Size, p.Done())
	}
}
