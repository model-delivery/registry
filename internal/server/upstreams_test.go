// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package server_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/model-delivery/registry/internal/client"
	"github.com/model-delivery/registry/internal/registry"
	"github.com/model-delivery/registry/internal/regtest"
	"github.com/model-delivery/registry/internal/server"
)

// These tests put several registries in front of one, each playing an
// upstream, and switch them off and on.

// switchHub is a registry playing an upstream, behind a front that can be
// told to be down, to refuse access or to not have anything, and that
// records the Authorization of every request it receives.
type switchHub struct {
	inst *regtest.Instance
	url  string
	// mode is "" (serve), "down" (503), "denied" (401) or "absent" (404).
	mode atomic.Value

	mu    sync.Mutex
	auths []string
}

func newSwitchHub(t *testing.T) *switchHub {
	t.Helper()
	return newSwitchHubWith(t, server.Config{})
}

// newSwitchHubWith is newSwitchHub with the hub registry configured by cfg.
func newSwitchHubWith(t *testing.T, cfg server.Config) *switchHub {
	t.Helper()
	cfg.AnonymousRead = true
	h := &switchHub{inst: regtest.Start(t, cfg)}
	h.mode.Store("")
	target, err := url.Parse(h.inst.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.ErrorLog = log.New(io.Discard, "", 0)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		h.auths = append(h.auths, r.Header.Get("Authorization"))
		h.mu.Unlock()
		switch h.mode.Load().(string) {
		case "down":
			http.Error(w, "down for maintenance", http.StatusServiceUnavailable)
		case "denied":
			http.Error(w, "who are you", http.StatusUnauthorized)
		case "absent":
			w.Header().Set("X-Error-Code", "RepoNotFound")
			http.Error(w, "no such repository", http.StatusNotFound)
		default:
			// The hub registry's own tokens are not the ones sent here.
			r.Header.Del("Authorization")
			proxy.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(front.Close)
	h.url = front.URL
	return h
}

func (h *switchHub) set(mode string) { h.mode.Store(mode) }

func (h *switchHub) authorizations() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.auths...)
}

// stoppedURL is the address of a server that is no longer there.
func stoppedURL(t *testing.T) string {
	t.Helper()
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	return gone.URL
}

// several is a registry configured with the given upstreams, in order.
func several(t *testing.T, cfg server.Config, upstreams ...server.UpstreamConfig) *regtest.Instance {
	t.Helper()
	cfg.AnonymousRead = true
	cfg.Upstreams = upstreams
	return regtest.Start(t, cfg)
}

func TestMirrorFromSeveralUpstreams(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tests := []struct {
		name        string
		first       string // the first hub's mode, or "stopped"
		second      string
		wantFrom    int    // which hub provides it; 0 for a failure
		wantErr     string // what the failure says
		wantMissing bool   // the failure is "not found"
	}{
		{name: "the first has it", wantFrom: 1},
		{name: "the first does not have the repository", first: "absent", wantFrom: 2},
		{name: "the first is down", first: "down", wantFrom: 2},
		{name: "the first is stopped", first: "stopped", wantFrom: 2},
		{name: "the first refuses access", first: "denied", wantFrom: 2},
		{name: "neither has it", first: "absent", second: "absent", wantErr: "not found upstream", wantMissing: true},
		{name: "both fail", first: "down", second: "stopped", wantErr: "upstream returned 503"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			first, second := newSwitchHub(t), newSwitchHub(t)
			// Pushed at different times, the two revisions have different ids.
			pushed := []client.PushResult{
				push(t, first.inst, "acme/tiny", modelFiles, client.PushOptions{}),
				push(t, second.inst, "acme/tiny", modelFiles, client.PushOptions{}),
			}
			first.set(tc.first)
			second.set(tc.second)
			firstURL, secondURL := first.url, second.url
			if tc.first == "stopped" {
				firstURL = stoppedURL(t)
			}
			if tc.second == "stopped" {
				secondURL = stoppedURL(t)
			}
			local := several(t, server.Config{},
				server.UpstreamConfig{URL: firstURL, Token: "secret-for-the-first"},
				server.UpstreamConfig{URL: secondURL, Token: "secret-for-the-second"})

			done, err := client.New(local.URL, local.Write).Mirror(ctx, "acme/tiny", "main", "", nil)
			if tc.wantFrom == 0 {
				var apiErr *client.APIError
				if !errors.As(err, &apiErr) || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("got %v, want an API error mentioning %q", err, tc.wantErr)
				}
				wantStatus := http.StatusBadGateway
				if tc.wantMissing {
					wantStatus = http.StatusNotFound
				}
				if apiErr.Status != wantStatus {
					t.Fatalf("status %d, want %d: %v", apiErr.Status, wantStatus, err)
				}
				for _, want := range []string{"upstream 1 (", "upstream 2 ("} {
					if !strings.Contains(err.Error(), want) {
						t.Fatalf("the error %q does not name %q", err, want)
					}
				}
				if strings.Contains(err.Error(), "secret-for") || strings.Contains(err.Error(), "maintenance") {
					t.Fatalf("the error carries a token or an upstream's body: %v", err)
				}
				if _, err := local.Reg.GetRepo(ctx, "acme/tiny"); !errors.Is(err, registry.ErrRepoNotFound) {
					t.Fatalf("a repository was created: %v", err)
				}
				return
			}
			if err != nil || done.SHA != pushed[tc.wantFrom-1].SHA || done.Files != len(modelFiles) {
				t.Fatalf("mirror: %+v, %v; want upstream %d's revision", done, err, tc.wantFrom)
			}
			want := []string{first.url, second.url}[tc.wantFrom-1]
			c, err := local.Reg.Resolve(ctx, "acme/tiny", "main")
			if err != nil || c.Upstream != want {
				t.Fatalf("the revision came from %q (%v), want %s", c.Upstream, err, want)
			}
			repo, err := local.Reg.GetRepo(ctx, "acme/tiny")
			if err != nil || repo.Upstream != want {
				t.Fatalf("the repository's upstream is %q (%v), want %s", repo.Upstream, err, want)
			}
			// Each token went to its own upstream only.
			for _, auth := range first.authorizations() {
				if auth != "" && auth != "Bearer secret-for-the-first" {
					t.Fatalf("the first upstream got Authorization %q", auth)
				}
			}
			for _, auth := range second.authorizations() {
				if auth != "" && auth != "Bearer secret-for-the-second" {
					t.Fatalf("the second upstream got Authorization %q", auth)
				}
			}
		})
	}
}

// A mirror of every ref, and a mirror by revision id, come from the second
// upstream when the first does not have the repository.
func TestMirrorAllRefsAndARevisionIDFromTheSecondUpstream(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	first, second := newSwitchHub(t), newSwitchHub(t)
	pushed := push(t, second.inst, "acme/tiny", modelFiles, client.PushOptions{})
	tagged := push(t, second.inst, "acme/tiny", map[string]string{"weights.bin": "v1"}, client.PushOptions{Branch: "release", Tags: []string{"v1"}})
	push(t, first.inst, "acme/other", modelFiles, client.PushOptions{})
	local := several(t, server.Config{}, server.UpstreamConfig{URL: first.url}, server.UpstreamConfig{URL: second.url})
	cl := client.New(local.URL, local.Write)

	done, err := cl.MirrorAllRefs(ctx, "acme/tiny", "", nil)
	if err != nil || len(done.Refs) != 3 {
		t.Fatalf("mirror of every ref: %+v, %v", done, err)
	}
	for _, r := range done.Refs {
		if r.Outcome != "mirrored" {
			t.Fatalf("ref %s: %s (%s)", r.Name, r.Outcome, r.Detail)
		}
	}
	for ref, want := range map[string]string{"main": pushed.SHA, "release": tagged.SHA, "v1": tagged.SHA} {
		c, err := local.Reg.Resolve(ctx, "acme/tiny", ref)
		if err != nil || c.SHA != want || c.Upstream != second.url {
			t.Fatalf("%s: %+v, %v", ref, c, err)
		}
	}

	other := push(t, second.inst, "acme/second-only", modelFiles, client.PushOptions{})
	byID, err := cl.Mirror(ctx, "acme/second-only", other.SHA, "", nil)
	if err != nil || byID.SHA != other.SHA || byID.Ref != "" {
		t.Fatalf("mirror by revision id: %+v, %v", byID, err)
	}
}

// A token the mirror request supplies goes to the first upstream only.
func TestSuppliedUpstreamTokenGoesToTheFirstUpstreamOnly(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	first, second := newSwitchHub(t), newSwitchHub(t)
	pushed := push(t, second.inst, "acme/tiny", modelFiles, client.PushOptions{})
	first.set("absent")
	local := several(t, server.Config{},
		server.UpstreamConfig{URL: first.url},
		server.UpstreamConfig{URL: second.url, Token: "configured-for-the-second"})
	done, err := client.New(local.URL, local.Write).Mirror(ctx, "acme/tiny", "main", "supplied-by-the-caller", nil)
	if err != nil || done.SHA != pushed.SHA {
		t.Fatalf("mirror: %+v, %v", done, err)
	}
	seen := first.authorizations()
	if len(seen) == 0 || seen[0] != "Bearer supplied-by-the-caller" {
		t.Fatalf("the first upstream got %q", seen)
	}
	for _, auth := range second.authorizations() {
		if strings.Contains(auth, "supplied") {
			t.Fatal("the supplied token went to the second upstream")
		}
		if auth != "" && auth != "Bearer configured-for-the-second" {
			t.Fatalf("the second upstream got Authorization %q", auth)
		}
	}
}

// Pull-through with the first upstream down: a revision is listed by the
// second, and a file larger than the hold-back is streamed from it, for a
// model and a dataset.
func TestPullThroughWhenTheFirstUpstreamIsDown(t *testing.T) {
	t.Parallel()
	large := strings.Repeat("weights of a model that has more than a mebibyte ", 30000)
	files := map[string]string{"config.json": `{"model_type":"tiny"}`, "model.safetensors": large}
	for _, key := range []string{"acme/tiny", "datasets/acme/tiny"} {
		t.Run(key, func(t *testing.T) {
			t.Parallel()
			second := newSwitchHub(t)
			pushed := push(t, second.inst, key, files, client.PushOptions{})
			local := several(t, server.Config{PullThrough: true},
				server.UpstreamConfig{URL: stoppedURL(t)},
				server.UpstreamConfig{URL: second.url})
			resp := do(t, http.MethodGet, local.URL+"/"+key+"/resolve/main/model.safetensors", "", nil, nil)
			if got := body(t, resp); resp.StatusCode != http.StatusOK || got != large {
				t.Fatalf("status %d, %d bytes, want the file (%d bytes)", resp.StatusCode, len(got), len(large))
			}
			if resp.Header.Get("X-Repo-Commit") != pushed.SHA {
				t.Fatalf("X-Repo-Commit %q, want %s", resp.Header.Get("X-Repo-Commit"), pushed.SHA)
			}
			c, err := local.Reg.Resolve(context.Background(), key, "main")
			if err != nil || c.Upstream != second.url {
				t.Fatalf("the revision came from %q (%v)", c.Upstream, err)
			}
			if resp := do(t, http.MethodGet, local.URL+"/"+key+"/resolve/main/config.json", "", nil, nil); body(t, resp) != files["config.json"] {
				t.Fatal("config.json differs")
			}
		})
	}
}

// A revision listed by the first upstream, which then goes down before a
// large file of it is fetched: the file is streamed from the second, which
// has the same revision, and verified against the digest the first listed.
func TestStreamedFileComesFromTheNextUpstream(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	large := strings.Repeat("weights of a model that has more than a mebibyte ", 30000)
	files := map[string]string{"config.json": `{"model_type":"tiny"}`, "model.safetensors": large}
	first := newSwitchHub(t)
	pushed := push(t, first.inst, "acme/tiny", files, client.PushOptions{})
	// The second holds the same revision: it mirrored it from the first.
	second := newSwitchHubWith(t, server.Config{Upstream: first.url})
	if _, err := client.New(second.inst.URL, second.inst.Write).Mirror(ctx, "acme/tiny", "main", "", nil); err != nil {
		t.Fatal(err)
	}
	local := several(t, server.Config{PullThrough: true}, server.UpstreamConfig{URL: first.url}, server.UpstreamConfig{URL: second.url})
	if resp := do(t, http.MethodHead, local.URL+"/acme/tiny/resolve/main/model.safetensors", "", nil, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("HEAD: %d", resp.StatusCode)
	}
	c, err := local.Reg.Resolve(ctx, "acme/tiny", "main")
	if err != nil || c.SHA != pushed.SHA || c.Upstream != first.url {
		t.Fatalf("listed: %+v, %v", c, err)
	}
	first.set("down")
	resp := do(t, http.MethodGet, local.URL+"/acme/tiny/resolve/main/model.safetensors", "", nil, nil)
	if got := body(t, resp); resp.StatusCode != http.StatusOK || got != large {
		t.Fatalf("status %d, %d bytes, want the file", resp.StatusCode, len(got))
	}
	// A bounded range is answered from the stored file, so once it has been
	// answered the fetch is over.
	resp = do(t, http.MethodGet, local.URL+"/acme/tiny/resolve/main/model.safetensors", "", nil, map[string]string{"Range": "bytes=0-6"})
	if got := body(t, resp); resp.StatusCode != http.StatusPartialContent || got != large[:7] {
		t.Fatalf("range: status %d, %q", resp.StatusCode, got)
	}
	if n, err := local.Reg.PendingCount(ctx, c); err != nil || n != 1 {
		t.Fatalf("%d files pending (%v), want only config.json", n, err)
	}
}

// Upstreams that disagree about a branch: the first that has the
// repository decides; a later one is asked only when the earlier ones do
// not have the repository or are down, and never for a name the first has
// the repository and not the name.
func TestNamesFollowTheFirstUpstreamThatHasTheRepository(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	first, second := newSwitchHub(t), newSwitchHub(t)
	fromFirst := push(t, first.inst, "acme/tiny", map[string]string{"weights.bin": "the first's main"}, client.PushOptions{})
	fromSecond := push(t, second.inst, "acme/tiny", map[string]string{"weights.bin": "the second's main"}, client.PushOptions{})
	push(t, second.inst, "acme/tiny", map[string]string{"weights.bin": "only the second has dev"}, client.PushOptions{Branch: "dev"})
	if fromFirst.SHA == fromSecond.SHA {
		t.Fatal("the hubs agree; the test needs them not to")
	}
	resolve := func(local *regtest.Instance, rev string) (string, int) {
		t.Helper()
		resp := do(t, http.MethodGet, local.URL+"/api/models/acme/tiny/revision/"+rev, "", nil, nil)
		var doc struct {
			SHA string `json:"sha"`
		}
		_ = json.Unmarshal([]byte(body(t, resp)), &doc)
		return doc.SHA, resp.StatusCode
	}

	both := several(t, server.Config{PullThrough: true}, server.UpstreamConfig{URL: first.url}, server.UpstreamConfig{URL: second.url})
	if sha, status := resolve(both, "main"); status != http.StatusOK || sha != fromFirst.SHA {
		t.Fatalf("main resolves to %s (%d), want the first upstream's %s", sha, status, fromFirst.SHA)
	}
	if _, status := resolve(both, "dev"); status != http.StatusNotFound {
		t.Fatalf("dev, which the first upstream does not have and is authoritative for: %d, want 404", status)
	}

	first.set("down")
	down := several(t, server.Config{PullThrough: true}, server.UpstreamConfig{URL: first.url}, server.UpstreamConfig{URL: second.url})
	if sha, status := resolve(down, "main"); status != http.StatusOK || sha != fromSecond.SHA {
		t.Fatalf("with the first down, main resolves to %s (%d), want the second's %s", sha, status, fromSecond.SHA)
	}
	if _, err := down.Reg.Resolve(ctx, "acme/tiny", fromFirst.SHA); !errors.Is(err, registry.ErrRevisionNotFound) {
		t.Fatalf("the first upstream's revision is recorded: %v", err)
	}
}

// A followed branch does not flip back and forth between two upstreams
// that disagree while the first comes and goes: it moves only on the word
// of the upstream it came from, or of one earlier in the list.
func TestSyncDoesNotFlipFlopBetweenUpstreams(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	first, second := newSwitchHub(t), newSwitchHub(t)
	newer := push(t, first.inst, "acme/tiny", map[string]string{"weights.bin": "version two"}, client.PushOptions{})
	older := push(t, second.inst, "acme/tiny", map[string]string{"weights.bin": "version one"}, client.PushOptions{})
	head := func(local *regtest.Instance) string {
		t.Helper()
		c, err := local.Reg.Resolve(ctx, "acme/tiny", "main")
		if err != nil {
			t.Fatal(err)
		}
		return c.SHA
	}
	check := func(local *regtest.Instance, wantOutcome, wantHead string) {
		t.Helper()
		status, doc := syncNow(t, local, "acme/tiny")
		if status != http.StatusOK || doc.outcome("main") != wantOutcome {
			t.Fatalf("sync: status %d, main %q (%s), want %q", status, doc.outcome("main"), doc.Error, wantOutcome)
		}
		if got := head(local); got != wantHead {
			t.Fatalf("main is at %s, want %s", got, wantHead)
		}
	}

	t.Run("mirrored from the first", func(t *testing.T) {
		first.set("")
		local := several(t, server.Config{}, server.UpstreamConfig{URL: first.url}, server.UpstreamConfig{URL: second.url})
		mirrorMain(t, local, "acme/tiny")
		mustFollow(t, local, "acme/tiny", `{"branch":"main"}`)
		check(local, "unchanged", newer.SHA)
		// The first goes down: the second answers with its older main, and
		// the branch, which came from the first, stays.
		first.set("down")
		status, doc := syncNow(t, local, "acme/tiny")
		if status != http.StatusOK || doc.outcome("main") != "held" || !strings.Contains(doc.Refs[0].Detail, "upstream 1") {
			t.Fatalf("sync with the first down: %d %+v", status, doc)
		}
		if head(local) != newer.SHA {
			t.Fatal("main moved back to the second upstream's revision")
		}
		if f := followEntry(t, local, "acme/tiny"); f.Failures != 0 || f.LastError != "" {
			t.Fatalf("a held branch was recorded as a failure: %+v", f)
		}
		// And back: nothing to do.
		first.set("")
		check(local, "unchanged", newer.SHA)
		first.set("down")
		check(local, "held", newer.SHA)
	})

	t.Run("mirrored from the second while the first was down", func(t *testing.T) {
		first.set("down")
		local := several(t, server.Config{}, server.UpstreamConfig{URL: first.url}, server.UpstreamConfig{URL: second.url})
		mirrorMain(t, local, "acme/tiny")
		if head(local) != older.SHA {
			t.Fatal("main did not come from the second upstream")
		}
		mustFollow(t, local, "acme/tiny", `{"branch":"main"}`)
		check(local, "unchanged", older.SHA)
		// The first, earlier in the list, is back: its word moves the branch.
		first.set("")
		check(local, "mirrored", newer.SHA)
		// From then on the second cannot move it back.
		first.set("down")
		check(local, "held", newer.SHA)
		first.set("")
		check(local, "unchanged", newer.SHA)
	})
}

// The operator can see the upstreams in order and how each is doing, and
// the metrics count them by position, with no address or token anywhere.
func TestUpstreamStatusAndMetrics(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	first, second := newSwitchHub(t), newSwitchHub(t)
	push(t, second.inst, "acme/tiny", modelFiles, client.PushOptions{})
	first.set("down")
	local := several(t, server.Config{PullThrough: true},
		server.UpstreamConfig{URL: first.url, Token: "secret-for-the-first"},
		server.UpstreamConfig{URL: second.url})
	if _, err := client.New(local.URL, local.Write).Mirror(ctx, "acme/tiny", "main", "", nil); err != nil {
		t.Fatal(err)
	}

	resp := do(t, http.MethodGet, local.URL+"/api/v1/upstreams", local.Admin, nil, nil)
	raw := body(t, resp)
	if resp.StatusCode != http.StatusOK || strings.Contains(raw, "secret-for") {
		t.Fatalf("status %d: %s", resp.StatusCode, raw)
	}
	var doc struct {
		Upstreams []struct {
			Position         int    `json:"position"`
			URL              string `json:"url"`
			Token            bool   `json:"token"`
			Breaker          string `json:"breaker"`
			LastSuccess      string `json:"last_success"`
			LastFailure      string `json:"last_failure"`
			LastFailureCause string `json:"last_failure_cause"`
			Reason           string `json:"last_failure_reason"`
		} `json:"upstreams"`
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Upstreams) != 2 {
		t.Fatalf("upstreams: %s", raw)
	}
	one, two := doc.Upstreams[0], doc.Upstreams[1]
	if one.Position != 1 || one.URL != first.url || !one.Token || one.LastFailureCause != "unavailable" || one.Reason != "it answered 503" || one.LastFailure == "" {
		t.Fatalf("the first upstream: %+v", one)
	}
	if two.Position != 2 || two.URL != second.url || two.Token || two.Breaker != "closed" || two.LastSuccess == "" || two.LastFailure != "" {
		t.Fatalf("the second upstream: %+v", two)
	}
	if strings.Contains(one.Reason, "acme") {
		t.Fatalf("the reason names a repository: %q", one.Reason)
	}

	resp = do(t, http.MethodGet, local.URL+"/metrics", "", nil, nil)
	text := body(t, resp)
	for _, want := range []string{
		`modelregistry_upstream_failures_total{upstream="1",cause="unavailable"} 1`,
		`modelregistry_upstream_served_total{upstream="2",what="listing"} 1`,
		`modelregistry_upstream_served_total{upstream="2",what="file"} ` + itoa(len(modelFiles)),
		`modelregistry_upstream_breaker_state{upstream="1"} 0`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the metrics do not say %s", want)
		}
	}
	for _, leak := range []string{first.url, second.url, strings.TrimPrefix(first.url, "http://"), "secret-for"} {
		if strings.Contains(text, leak) {
			t.Errorf("the metrics contain %q", leak)
		}
	}
	if strings.Contains(text, `upstream="3"`) {
		t.Error("the metrics have series for an upstream that is not configured")
	}
}

func itoa(n int) string { return strconv.Itoa(n) }

// A password written in an upstream's address is used to reach it, and
// shown to no one: not in a repository, a revision or its message, through
// the API or the web UI.
func TestUpstreamPasswordIsNeverShown(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const password = "s3cr3t-pass"
	hub := newSwitchHub(t)
	push(t, hub.inst, "acme/tiny", modelFiles, client.PushOptions{})
	push(t, hub.inst, "acme/lazy", modelFiles, client.PushOptions{})
	withPassword := strings.Replace(hub.url, "http://", "http://svc:"+password+"@", 1)
	local := several(t, server.Config{PullThrough: true}, server.UpstreamConfig{URL: withPassword})

	// One repository mirrored, one pulled through.
	if _, err := client.New(local.URL, local.Write).Mirror(ctx, "acme/tiny", "main", "", nil); err != nil {
		t.Fatal(err)
	}
	resp := do(t, http.MethodGet, local.URL+"/acme/lazy/resolve/main/config.json", "", nil, nil)
	if got := body(t, resp); resp.StatusCode != http.StatusOK || got != modelFiles["config.json"] {
		t.Fatalf("pull-through: %d %q", resp.StatusCode, got)
	}

	// The password still went to the upstream.
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("svc:"+password))
	if auths := hub.authorizations(); len(auths) == 0 || !slices.Contains(auths, basic) {
		t.Fatalf("the upstream was sent Authorization %q, want %q", auths, basic)
	}

	for _, path := range []string{
		"/api/v1/repos",
		"/api/v1/repos/acme/tiny",
		"/api/v1/repos/acme/tiny/revisions/main",
		"/api/v1/repos/acme/lazy",
		"/api/v1/repos/acme/lazy/revisions/main",
		"/api/models/acme/tiny/revision/main",
		"/",
		"/ui/repo/acme/tiny",
		"/ui/repo/acme/lazy",
	} {
		resp := do(t, http.MethodGet, local.URL+path, "", nil, nil)
		got := body(t, resp)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, resp.StatusCode, got)
		}
		if strings.Contains(got, password) {
			t.Errorf("GET %s shows the upstream's password", path)
		}
	}
	// What is stored names the upstream, with the password masked.
	for _, key := range []string{"acme/tiny", "acme/lazy"} {
		repo, err := local.Reg.GetRepo(ctx, key)
		if err != nil || repo.Upstream != "http://svc:xxxxx@"+strings.TrimPrefix(hub.url, "http://") {
			t.Fatalf("%s: upstream %q, %v", key, repo.Upstream, err)
		}
	}
}
