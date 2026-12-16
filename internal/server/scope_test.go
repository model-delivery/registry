// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package server_test

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/model-delivery/registry/internal/client"
	"github.com/model-delivery/registry/internal/registry"
	"github.com/model-delivery/registry/internal/regtest"
	"github.com/model-delivery/registry/internal/server"
)

// An upstream's scope keeps a namespace to it, for names the registry does
// not hold yet as well as those it does: the private hub listed first is
// down, and the public hub listed after it is not asked about acme/secret,
// which the private hub's scope claims. The same request without a scope
// falls back to the public hub (TestANameTheRegistryDoesNotHoldFallsBackWithoutAScope).
// The other way round, the private hub is not asked about what its scope
// does not claim.
func TestScopeKeepsANamespaceToItsUpstreams(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	private, public := newSwitchHub(t), newSwitchHub(t)
	push(t, private.inst, "acme/secret", map[string]string{"config.json": "INTERNAL"}, client.PushOptions{})
	push(t, public.inst, "acme/secret", map[string]string{"config.json": "EVIL"}, client.PushOptions{})
	push(t, public.inst, "other/open", map[string]string{"config.json": "PUBLIC"}, client.PushOptions{})
	local := several(t, server.Config{PullThrough: true},
		server.UpstreamConfig{URL: private.url, Scope: []string{"acme/*"}}, server.UpstreamConfig{URL: public.url})

	private.set("down")
	asked := asksOf(public)
	if status, got := fileAt(t, local.URL, "acme/secret", "main", "config.json"); status != http.StatusBadGateway || strings.Contains(got, "EVIL") {
		t.Fatalf("with the private hub down: %d %q, want 502", status, got)
	}
	if _, err := client.New(local.URL, local.Write).Mirror(ctx, "acme/secret", "main", "", nil); err == nil {
		t.Fatal("a mirror with the private hub down succeeded")
	}
	if asksOf(public) != asked {
		t.Fatal("the public hub was asked about a name the private hub's scope claims")
	}
	if _, err := local.Reg.GetRepo(ctx, "acme/secret"); !errors.Is(err, registry.ErrRepoNotFound) {
		t.Fatalf("something was recorded: %v", err)
	}

	asked = asksOf(private)
	if status, got := fileAt(t, local.URL, "other/open", "main", "config.json"); status != http.StatusOK || got != "PUBLIC" {
		t.Fatalf("a name no scope claims: %d %q", status, got)
	}
	if asksOf(private) != asked {
		t.Fatal("the private hub was asked about a name its scope does not claim")
	}

	private.set("")
	if status, got := fileAt(t, local.URL, "acme/secret", "main", "config.json"); status != http.StatusOK || got != "INTERNAL" {
		t.Fatalf("once the private hub is back: %d %q", status, got)
	}
}

// Audit scenario A with a scope: the public hub is listed first and already
// has the private name. With the private hub scoped to the namespace, the
// first fetch comes from it, and a sync never asks the public hub.
func TestScopeKeepsAHubListedFirstAwayFromANamespace(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	public, private := newSwitchHub(t), newSwitchHub(t)
	internal := push(t, private.inst, "acme/secret", map[string]string{"config.json": "INTERNAL"}, client.PushOptions{})
	push(t, public.inst, "acme/secret", map[string]string{"config.json": "EVIL"}, client.PushOptions{})
	push(t, public.inst, "acme/secret", map[string]string{"config.json": "EVIL"}, client.PushOptions{Branch: "extra"})
	local := several(t, server.Config{PullThrough: true},
		server.UpstreamConfig{URL: public.url}, server.UpstreamConfig{URL: private.url, Scope: []string{"acme/*"}})

	asked := asksOf(public)
	if status, got := fileAt(t, local.URL, "acme/secret", "main", "config.json"); status != http.StatusOK || got != "INTERNAL" {
		t.Fatalf("first fetch: %d %q", status, got)
	}
	mustFollow(t, local, "acme/secret", `{"all_refs":true}`)
	if status, doc := syncNow(t, local, "acme/secret"); status != http.StatusOK || doc.outcome("extra") != "" {
		t.Fatalf("sync: %d %+v", status, doc)
	}
	if asksOf(public) != asked {
		t.Fatal("the public hub was asked about the private hub's namespace")
	}
	if mainOf(t, local, "acme/secret") != internal.SHA {
		t.Fatal("main is not the private hub's")
	}
	if repo, err := local.Reg.GetRepo(ctx, "acme/secret"); err != nil || repo.Upstream != private.url {
		t.Fatalf("upstream %q, %v", repo.Upstream, err)
	}
}

// A dataset pattern names datasets, and a model pattern models: the same
// namespace as a model and as a dataset can belong to different upstreams.
func TestScopeOfDatasets(t *testing.T) {
	t.Parallel()
	private, public := newSwitchHub(t), newSwitchHub(t)
	for _, key := range []string{"acme/table", "datasets/acme/table"} {
		push(t, private.inst, key, map[string]string{"config.json": "PRIVATE " + key}, client.PushOptions{})
		push(t, public.inst, key, map[string]string{"config.json": "PUBLIC " + key}, client.PushOptions{})
	}
	local := several(t, server.Config{PullThrough: true},
		server.UpstreamConfig{URL: public.url}, server.UpstreamConfig{URL: private.url, Scope: []string{"datasets/acme/*"}})
	for key, want := range map[string]string{
		"datasets/acme/table": "PRIVATE datasets/acme/table",
		"acme/table":          "PUBLIC acme/table",
	} {
		if status, got := fileAt(t, local.URL, key, "main", "config.json"); status != http.StatusOK || got != want {
			t.Errorf("%s: %d %q, want %q", key, status, got, want)
		}
	}
}

// Scopes apply to bytes too: a file of a repository the private hub's scope
// does not claim is not fetched from it, even when the hub the listing came
// from is down and the private hub holds the same revision. Without the
// scope it would be (TestStreamedFileComesFromTheNextUpstream).
func TestScopeAppliesToFiles(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	public := newSwitchHub(t)
	push(t, public.inst, "other/tiny", modelFiles, client.PushOptions{})
	// The private hub holds the same revision: it mirrored it.
	private := newSwitchHubWith(t, server.Config{Upstream: public.url})
	if _, err := client.New(private.inst.URL, private.inst.Write).Mirror(ctx, "other/tiny", "main", "", nil); err != nil {
		t.Fatal(err)
	}
	local := several(t, server.Config{PullThrough: true},
		server.UpstreamConfig{URL: private.url, Scope: []string{"acme/*"}}, server.UpstreamConfig{URL: public.url})
	if resp := do(t, http.MethodHead, local.URL+"/other/tiny/resolve/main/config.json", "", nil, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("HEAD: %d", resp.StatusCode)
	}
	public.set("down")
	asked := asksOf(private)
	if status, _ := fileAt(t, local.URL, "other/tiny", "main", "config.json"); status != http.StatusBadGateway {
		t.Fatalf("status %d, want 502", status)
	}
	if asksOf(private) != asked {
		t.Fatal("the private hub was asked for a file of a repository outside its scope")
	}
}

// A repository bound to an upstream whose scope, after a restart, no longer
// matches it: the server starts and warns, naming it; a sync fails and
// holds its refs, as when its upstream is down; the API shows it as out of
// scope; and a rebinding mirror moves it to an upstream in scope.
func TestARepositoryOutsideItsUpstreamsScope(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	first, second := newSwitchHub(t), newSwitchHub(t)
	held := push(t, first.inst, "acme/tiny", with("config.json", `{"from":"first"}`), client.PushOptions{})
	moved := push(t, second.inst, "acme/tiny", with("config.json", `{"from":"second"}`), client.PushOptions{})
	before := several(t, server.Config{}, server.UpstreamConfig{URL: first.url}, server.UpstreamConfig{URL: second.url})
	mirrorMain(t, before, "acme/tiny")
	mustFollow(t, before, "acme/tiny", `{"branch":"main"}`)

	logs := &regtest.LogBuffer{}
	after := *before
	after.URL = regtest.Serve(t, before.Reg, server.Config{AnonymousRead: true, Logger: slog.New(slog.NewTextHandler(logs, nil)),
		Upstreams: []server.UpstreamConfig{{URL: first.url, Scope: []string{"other/*"}}, {URL: second.url}}})
	if !strings.Contains(logs.String(), "scope does not cover them") || !strings.Contains(logs.String(), "repos=acme/tiny") ||
		!strings.Contains(logs.String(), "count=1") {
		t.Fatalf("no start-up warning naming it:\n%s", logs.String())
	}

	asked := asksOf(first) + asksOf(second)
	status, doc := syncNow(t, &after, "acme/tiny")
	if status != http.StatusBadGateway || doc.outcome("main") != "held" || !strings.Contains(doc.Error, "--rebind") {
		t.Fatalf("sync: %d %+v", status, doc)
	}
	if asksOf(first)+asksOf(second) != asked {
		t.Fatal("an upstream was asked about its names")
	}
	admin := client.New(after.URL, after.Admin)
	if d, err := admin.Repo(ctx, "acme/tiny"); err != nil || d.Binding != client.BindingOutOfScope || d.UpstreamPosition != 1 {
		t.Fatalf("binding %d %q (%v)", d.UpstreamPosition, d.Binding, err)
	}
	if mainOf(t, &after, "acme/tiny") != held.SHA {
		t.Fatal("main moved")
	}

	if _, err := admin.MirrorRebind(ctx, "acme/tiny", "main", "", false, nil); err != nil {
		t.Fatalf("rebind: %v", err)
	}
	if mainOf(t, &after, "acme/tiny") != moved.SHA {
		t.Fatal("main is not the second upstream's after the rebind")
	}
	if d, err := admin.Repo(ctx, "acme/tiny"); err != nil || d.Binding != client.BindingBound || d.UpstreamPosition != 2 {
		t.Fatalf("after the rebind: binding %d %q (%v)", d.UpstreamPosition, d.Binding, err)
	}
}

// GET /api/v1/upstreams shows each upstream's scope, and none for one
// without.
func TestUpstreamsShowTheirScope(t *testing.T) {
	t.Parallel()
	in := several(t, server.Config{},
		server.UpstreamConfig{URL: "https://a.example", Scope: []string{"acme/*", "datasets/acme/*"}}, server.UpstreamConfig{URL: "https://b.example"})
	list, err := client.New(in.URL, in.Admin).Upstreams(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := list.Upstreams; len(got) != 2 || strings.Join(got[0].Scope, ",") != "acme/*,datasets/acme/*" || got[1].Scope != nil ||
		strings.Contains(string(list.Raw), `"scope":null`) {
		t.Fatalf("upstreams: %+v\n%s", got, list.Raw)
	}
}
