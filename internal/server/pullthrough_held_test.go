// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/model-delivery/registry/internal/client"
	"github.com/model-delivery/registry/internal/registry"
	"github.com/model-delivery/registry/internal/regtest"
	"github.com/model-delivery/registry/internal/server"
)

// Pull-through adds revisions and creates branches that do not exist. It
// never moves a branch the registry holds, and never changes where a held
// repository comes from: that is what mirroring and following are for. A
// name the upstream answers for under another name (after a rename, say)
// is no way around that.

// aliasHub is an upstream hub, a registry, behind a front that also answers
// for other names: asked about an alias, it answers about the repository
// the alias stands for, under that repository's own name, as a hub does
// after a rename.
type aliasHub struct {
	inst *regtest.Instance
	url  string

	mu      sync.Mutex
	aliases map[string]string
}

func newAliasHub(t *testing.T) *aliasHub {
	t.Helper()
	h := &aliasHub{inst: regtest.Start(t, server.Config{AnonymousRead: true}), aliases: map[string]string{}}
	target, err := url.Parse(h.inst.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.ErrorLog = log.New(io.Discard, "", 0)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		for from, to := range h.aliases {
			for _, prefix := range []string{"/api/models/", "/"} {
				if rest, ok := strings.CutPrefix(r.URL.Path, prefix+from+"/"); ok {
					r.URL.Path = prefix + to + "/" + rest
				}
			}
		}
		h.mu.Unlock()
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	h.url = front.URL
	return h
}

// alias makes the hub answer for from as for to.
func (h *aliasHub) alias(from, to string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.aliases[from] = to
}

// revisionOf asks the registry at base for the model info of repo at rev,
// the first request huggingface_hub makes, and returns the status and the
// revision id it answered with.
func revisionOf(t *testing.T, base, repo, rev string) (int, string) {
	t.Helper()
	resp := do(t, http.MethodGet, base+"/api/models/"+repo+"/revision/"+rev, "", nil, nil)
	var doc struct {
		SHA string `json:"sha"`
	}
	_ = json.Unmarshal([]byte(body(t, resp)), &doc)
	return resp.StatusCode, doc.SHA
}

// fileAt is the content the registry at base serves for path of repo at rev.
func fileAt(t *testing.T, base, repo, rev, path string) (int, string) {
	t.Helper()
	resp := do(t, http.MethodGet, base+"/"+repo+"/resolve/"+rev+"/"+path, "", nil, nil)
	return resp.StatusCode, body(t, resp)
}

// heldState is what the registry holds of a repository: its upstream, and
// every ref with the revision it names.
func heldState(t *testing.T, reg *registry.Registry, key string) (upstream string, refs map[string]string) {
	t.Helper()
	ctx := context.Background()
	repo, err := reg.GetRepo(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	list, err := reg.Refs(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	refs = map[string]string{}
	for _, r := range list {
		refs[r.Name] = r.SHA
	}
	return repo.Upstream, refs
}

func sameRefs(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// A request under another name the upstream resolves to a repository the
// registry holds is answered from what it holds, if the revision is there,
// and is "not found" otherwise. Nothing is recorded either way.
func TestPullThroughUnderAnotherNameLeavesAHeldRepository(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	hub := newAliasHub(t)
	vetted := push(t, hub.inst, "acme/model", map[string]string{"config.json": "VETTED"}, client.PushOptions{Tags: []string{"v1"}})
	logs := &regtest.LogBuffer{}
	local := regtest.Start(t, server.Config{AnonymousRead: true, Upstream: hub.url, PullThrough: true,
		Logger: slog.New(slog.NewTextHandler(logs, nil))})

	// The registry holds main and v1, from the upstream, at the vetted revision.
	for _, rev := range []string{"main", "v1"} {
		if status, got := fileAt(t, local.URL, "acme/model", rev, "config.json"); status != http.StatusOK || got != "VETTED" {
			t.Fatalf("%s: %d %q", rev, status, got)
		}
	}
	// Upstream, main moves on, a branch dev appears, and an old name now
	// stands for acme/model.
	newer := push(t, hub.inst, "acme/model", map[string]string{"config.json": "NEWER"}, client.PushOptions{})
	push(t, hub.inst, "acme/model", map[string]string{"config.json": "DEV"}, client.PushOptions{Branch: "dev"})
	hub.alias("acme/old-name", "acme/model")
	upstream, before := heldState(t, local.Reg, "acme/model")

	held := []struct{ name, rev string }{
		{"a held branch, at the registry's revision", "main"},
		{"a held tag", "v1"},
		{"a held revision id", vetted.SHA},
	}
	for _, tc := range held {
		if status, sha := revisionOf(t, local.URL, "acme/old-name", tc.rev); status != http.StatusOK || sha != vetted.SHA {
			t.Errorf("%s: status %d, revision %s; want 200 and the held %s", tc.name, status, sha, vetted.SHA)
		}
	}
	notHeld := []struct{ name, rev string }{
		{"a branch the registry does not have", "dev"},
		{"a revision id the registry does not have", newer.SHA},
	}
	for _, tc := range notHeld {
		resp := do(t, http.MethodGet, local.URL+"/api/models/acme/old-name/revision/"+tc.rev, "", nil, nil)
		if resp.StatusCode != http.StatusNotFound || resp.Header.Get("X-Error-Code") == "" {
			t.Errorf("%s: status %d, code %q; want a Hugging Face style 404", tc.name, resp.StatusCode, resp.Header.Get("X-Error-Code"))
		}
	}

	if got, after := heldState(t, local.Reg, "acme/model"); got != upstream || !sameRefs(before, after) {
		t.Fatalf("acme/model changed: upstream %q -> %q, refs %v -> %v", upstream, got, before, after)
	}
	if _, err := local.Reg.Resolve(ctx, "acme/model", newer.SHA); !errors.Is(err, registry.ErrRevisionNotFound) {
		t.Fatalf("the upstream's newer revision was recorded: %v", err)
	}
	if _, err := local.Reg.GetRepo(ctx, "acme/old-name"); !errors.Is(err, registry.ErrRepoNotFound) {
		t.Fatalf("a repository was created under the other name: %v", err)
	}
	if status, got := fileAt(t, local.URL, "acme/model", "main", "config.json"); status != http.StatusOK || got != "VETTED" {
		t.Fatalf("main now serves %d %q, want the vetted content", status, got)
	}
	if l := logs.String(); !strings.Contains(l, "acme/old-name") || !strings.Contains(l, "already holds") {
		t.Errorf("no log line says why the request was not found:\n%s", l)
	}
}

// With several upstreams, a later one cannot move a branch that came from
// an earlier one by answering for another name with the held repository's.
func TestPullThroughFromALaterUpstreamLeavesAHeldRepository(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	first, second := newAliasHub(t), newAliasHub(t)
	fromFirst := push(t, first.inst, "acme/model", map[string]string{"config.json": "FROM-FIRST"}, client.PushOptions{})
	local := several(t, server.Config{PullThrough: true}, server.UpstreamConfig{URL: first.url}, server.UpstreamConfig{URL: second.url})
	if status, got := fileAt(t, local.URL, "acme/model", "main", "config.json"); status != http.StatusOK || got != "FROM-FIRST" {
		t.Fatalf("first fetch: %d %q", status, got)
	}
	upstream, before := heldState(t, local.Reg, "acme/model")

	// On the second hub, someone has acme/model and a name that stands for it.
	fromSecond := push(t, second.inst, "acme/model", map[string]string{"config.json": "FROM-SECOND"}, client.PushOptions{})
	push(t, second.inst, "acme/model", map[string]string{"config.json": "FROM-SECOND"}, client.PushOptions{Branch: "dev"})
	second.alias("other/name", "acme/model")

	if status, sha := revisionOf(t, local.URL, "other/name", "main"); status != http.StatusOK || sha != fromFirst.SHA {
		t.Errorf("main under the other name: %d %s, want 200 and the held %s", status, sha, fromFirst.SHA)
	}
	if status, _ := revisionOf(t, local.URL, "other/name", "dev"); status != http.StatusNotFound {
		t.Errorf("dev under the other name: %d, want 404", status)
	}
	if got, after := heldState(t, local.Reg, "acme/model"); got != upstream || !sameRefs(before, after) {
		t.Fatalf("acme/model changed: upstream %q -> %q, refs %v -> %v", upstream, got, before, after)
	}
	if _, err := local.Reg.Resolve(ctx, "acme/model", fromSecond.SHA); !errors.Is(err, registry.ErrRevisionNotFound) {
		t.Fatalf("the second upstream's revision was recorded: %v", err)
	}
	if status, got := fileAt(t, local.URL, "acme/model", "main", "config.json"); status != http.StatusOK || got != "FROM-FIRST" {
		t.Fatalf("main now serves %d %q", status, got)
	}
}

// A client that asks for a repository by its own name, at a pinned
// revision or a held ref, sees what it saw before: held revisions are
// served, a revision id the registry lacks is recorded beside them, and a
// branch it lacks is created. The branches it holds stay where they are.
func TestPullThroughByTheCanonicalNameIsUnchanged(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	hub := newAliasHub(t)
	first := push(t, hub.inst, "acme/model", map[string]string{"config.json": "FIRST"}, client.PushOptions{})
	local := regtest.Start(t, server.Config{AnonymousRead: true, Upstream: hub.url, PullThrough: true})
	if status, got := fileAt(t, local.URL, "acme/model", first.SHA, "config.json"); status != http.StatusOK || got != "FIRST" {
		t.Fatalf("pinned first revision: %d %q", status, got)
	}
	if status, got := fileAt(t, local.URL, "acme/model", "main", "config.json"); status != http.StatusOK || got != "FIRST" {
		t.Fatalf("main: %d %q", status, got)
	}
	second := push(t, hub.inst, "acme/model", map[string]string{"config.json": "SECOND"}, client.PushOptions{})
	push(t, hub.inst, "acme/model", map[string]string{"config.json": "DEV"}, client.PushOptions{Branch: "dev"})

	for _, tc := range []struct{ rev, want string }{
		{first.SHA, "FIRST"},
		{"main", "FIRST"}, // pull-through does not refresh a held branch
		{second.SHA, "SECOND"},
		{"dev", "DEV"},
	} {
		if status, got := fileAt(t, local.URL, "acme/model", tc.rev, "config.json"); status != http.StatusOK || got != tc.want {
			t.Errorf("%s: %d %q, want %q", tc.rev, status, got, tc.want)
		}
	}
	_, refs := heldState(t, local.Reg, "acme/model")
	if refs["main"] != first.SHA || refs["dev"] == "" {
		t.Fatalf("refs %v: want main still at %s and dev created", refs, first.SHA)
	}
	if _, err := local.Reg.Resolve(ctx, "acme/model", second.SHA); err != nil {
		t.Fatalf("the pinned revision was not recorded: %v", err)
	}
}

// Mirroring and following move a branch as documented: pull-through's rule
// is not theirs.
func TestMirrorAndSyncStillMoveABranch(t *testing.T) {
	t.Parallel()
	hub := newAliasHub(t)
	push(t, hub.inst, "acme/model", map[string]string{"config.json": "FIRST"}, client.PushOptions{})
	push(t, hub.inst, "acme/other", map[string]string{"config.json": "FIRST"}, client.PushOptions{})
	local := regtest.Start(t, server.Config{AnonymousRead: true, Upstream: hub.url, PullThrough: true})
	cl := client.New(local.URL, local.Write)
	ctx := context.Background()
	for _, repo := range []string{"acme/model", "acme/other"} {
		if status, _ := fileAt(t, local.URL, repo, "main", "config.json"); status != http.StatusOK {
			t.Fatalf("%s: pull-through %d", repo, status)
		}
	}
	if _, err := cl.Follow(ctx, "acme/other", client.FollowOptions{Branch: "main"}); err != nil {
		t.Fatal(err)
	}
	moved := push(t, hub.inst, "acme/model", map[string]string{"config.json": "SECOND"}, client.PushOptions{})
	followed := push(t, hub.inst, "acme/other", map[string]string{"config.json": "SECOND"}, client.PushOptions{})

	if _, err := cl.Mirror(ctx, "acme/model", "main", "", nil); err != nil {
		t.Fatal(err)
	}
	if res, err := cl.Sync(ctx, "acme/other"); err != nil || !res.Changed {
		t.Fatalf("sync: %+v, %v", res, err)
	}
	for repo, want := range map[string]string{"acme/model": moved.SHA, "acme/other": followed.SHA} {
		if _, refs := heldState(t, local.Reg, repo); refs["main"] != want {
			t.Errorf("%s main = %s, want it moved to %s", repo, refs["main"], want)
		}
		if status, got := fileAt(t, local.URL, repo, "main", "config.json"); status != http.StatusOK || got != "SECOND" {
			t.Errorf("%s main serves %d %q", repo, status, got)
		}
	}
}
