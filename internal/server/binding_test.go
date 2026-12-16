// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package server_test

import (
	"context"
	"errors"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"

	"github.com/model-delivery/registry/internal/client"
	"github.com/model-delivery/registry/internal/registry"
	"github.com/model-delivery/registry/internal/regtest"
	"github.com/model-delivery/registry/internal/server"
)

// A repository the registry holds from an upstream is bound to it: its
// branches, tags and listings are asked of that upstream and of no other,
// whichever is listed first and whichever is down. File content still comes
// from any upstream that has the revision, as each file is verified against
// the recorded listing (TestStreamedFileComesFromTheNextUpstream).

// mainOf is the revision the registry's main of key names.
func mainOf(t *testing.T, in *regtest.Instance, key string) string {
	t.Helper()
	c, err := in.Reg.Resolve(context.Background(), key, "main")
	if err != nil {
		t.Fatal(err)
	}
	return c.SHA
}

// asksOf is how many requests h has received.
func asksOf(h *switchHub) int { return len(h.authorizations()) }

// A followed repository is checked against its own upstream only. When that
// one is down, the check fails and every followed ref is held; another
// upstream, earlier or later in the list, is not asked and adds nothing.
func TestSyncAsksOnlyTheUpstreamTheRepositoryComesFrom(t *testing.T) {
	t.Parallel()
	first, second := newSwitchHub(t), newSwitchHub(t)
	newer := push(t, first.inst, "acme/tiny", map[string]string{"weights.bin": "version two"}, client.PushOptions{})
	older := push(t, second.inst, "acme/tiny", map[string]string{"weights.bin": "version one"}, client.PushOptions{})
	push(t, second.inst, "acme/tiny", map[string]string{"weights.bin": "only the second has dev"}, client.PushOptions{Branch: "dev"})

	t.Run("it comes from the first, which goes down", func(t *testing.T) {
		first.set("")
		local := several(t, server.Config{}, server.UpstreamConfig{URL: first.url}, server.UpstreamConfig{URL: second.url})
		mirrorMain(t, local, "acme/tiny")
		mustFollow(t, local, "acme/tiny", `{"all_refs":true}`)
		if status, doc := syncNow(t, local, "acme/tiny"); status != http.StatusOK || doc.outcome("main") != "unchanged" {
			t.Fatalf("sync: %d %+v", status, doc)
		}

		first.set("down")
		asked := asksOf(second)
		status, doc := syncNow(t, local, "acme/tiny")
		if status != http.StatusBadGateway || doc.outcome("main") != "held" || !strings.Contains(doc.Refs[0].Detail, "upstream 1") ||
			!strings.Contains(doc.Error, "no other upstream is asked") {
			t.Fatalf("sync with its upstream down: %d %+v", status, doc)
		}
		if doc.outcome("dev") != "" || len(doc.Refs) != 1 {
			t.Fatalf("the other upstream's refs are reported: %+v", doc.Refs)
		}
		if asksOf(second) != asked {
			t.Fatal("the second upstream was asked about a repository that comes from the first")
		}
		if got := mainOf(t, local, "acme/tiny"); got != newer.SHA {
			t.Fatalf("main is at %s, want %s", got, newer.SHA)
		}
		if _, err := local.Reg.Resolve(context.Background(), "acme/tiny", "dev"); !errors.Is(err, registry.ErrRevisionNotFound) {
			t.Fatalf("dev was added from the second upstream: %v", err)
		}
		if f := followEntry(t, local, "acme/tiny"); f.Failures != 1 || !strings.Contains(f.LastError, "upstream 1") {
			t.Fatalf("the check was not recorded as a failure naming its upstream: %+v", f)
		}

		first.set("")
		if status, doc := syncNow(t, local, "acme/tiny"); status != http.StatusOK || doc.outcome("main") != "unchanged" {
			t.Fatalf("sync once it is back: %d %+v", status, doc)
		}
	})

	t.Run("it comes from the second, and the first is back", func(t *testing.T) {
		first.set("down")
		local := several(t, server.Config{}, server.UpstreamConfig{URL: first.url}, server.UpstreamConfig{URL: second.url})
		mirrorMain(t, local, "acme/tiny")
		if got := mainOf(t, local, "acme/tiny"); got != older.SHA {
			t.Fatalf("main came from elsewhere than the second upstream: %s", got)
		}
		mustFollow(t, local, "acme/tiny", `{"branch":"main"}`)
		first.set("")
		asked := asksOf(first)
		if status, doc := syncNow(t, local, "acme/tiny"); status != http.StatusOK || doc.outcome("main") != "unchanged" {
			t.Fatalf("sync: %d %+v", status, doc)
		}
		if asksOf(first) != asked {
			t.Fatal("the first upstream was asked about a repository that comes from the second")
		}
		if got := mainOf(t, local, "acme/tiny"); got != older.SHA {
			t.Fatalf("main moved to %s; it stays at the second upstream's %s", got, older.SHA)
		}
	})
}

// A public hub listed before the private hub a repository came from: once
// someone creates the same name there, a sync still asks only the private
// hub, and nothing of the public one is recorded or served.
func TestAHubListedFirstCannotTakeOverARepositoryFromAnother(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	public, private := newSwitchHub(t), newSwitchHub(t)
	internal := push(t, private.inst, "acme/secret", map[string]string{"config.json": "INTERNAL"}, client.PushOptions{})
	local := several(t, server.Config{PullThrough: true}, server.UpstreamConfig{URL: public.url}, server.UpstreamConfig{URL: private.url})
	if status, got := fileAt(t, local.URL, "acme/secret", "main", "config.json"); status != http.StatusOK || got != "INTERNAL" {
		t.Fatalf("first fetch: %d %q", status, got)
	}
	mustFollow(t, local, "acme/secret", `{"all_refs":true}`)

	// Someone creates acme/secret on the public hub, with a branch the
	// private hub does not have.
	evil := push(t, public.inst, "acme/secret", map[string]string{"config.json": "EVIL"}, client.PushOptions{})
	push(t, public.inst, "acme/secret", map[string]string{"config.json": "EVIL"}, client.PushOptions{Branch: "extra"})

	status, doc := syncNow(t, local, "acme/secret")
	if status != http.StatusOK || doc.Changed || doc.outcome("main") != "unchanged" || doc.outcome("extra") != "" {
		t.Fatalf("sync: %d %+v", status, doc)
	}
	if mainOf(t, local, "acme/secret") != internal.SHA {
		t.Fatal("main moved")
	}
	// Nor does a reader reach the public hub's revisions through the name.
	for _, rev := range []string{"extra", evil.SHA} {
		if status, _ := revisionOf(t, local.URL, "acme/secret", rev); status != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", rev, status)
		}
	}
	if status, got := fileAt(t, local.URL, "acme/secret", "main", "config.json"); status != http.StatusOK || got != "INTERNAL" {
		t.Fatalf("main serves %d %q", status, got)
	}
	if _, err := local.Reg.Resolve(ctx, "acme/secret", evil.SHA); !errors.Is(err, registry.ErrRevisionNotFound) {
		t.Fatalf("the public hub's revision was recorded: %v", err)
	}
	if repo, err := local.Reg.GetRepo(ctx, "acme/secret"); err != nil || repo.Upstream != private.url {
		t.Fatalf("the repository comes from %q (%v), want the private hub", repo.Upstream, err)
	}
}

// The private hub a repository came from is listed first and is down: a
// reader who asks for a branch or a revision the registry does not hold yet
// is told the upstream failed, and the public hub listed after it is not
// asked. Once the private hub is back, it answers.
func TestAHeldRepositoryIsNotAnsweredForWhileItsUpstreamIsDown(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	private, public := newSwitchHub(t), newSwitchHub(t)
	push(t, private.inst, "acme/secret", map[string]string{"config.json": "INTERNAL"}, client.PushOptions{})
	local := several(t, server.Config{PullThrough: true}, server.UpstreamConfig{URL: private.url}, server.UpstreamConfig{URL: public.url})
	if status, got := fileAt(t, local.URL, "acme/secret", "main", "config.json"); status != http.StatusOK || got != "INTERNAL" {
		t.Fatalf("first fetch: %d %q", status, got)
	}
	evil := push(t, public.inst, "acme/secret", map[string]string{"config.json": "EVIL"}, client.PushOptions{Branch: "dev"})

	private.set("down")
	asked := asksOf(public)
	for _, rev := range []string{"dev", evil.SHA} {
		if status, got := fileAt(t, local.URL, "acme/secret", rev, "config.json"); status != http.StatusBadGateway || strings.Contains(got, "EVIL") {
			t.Errorf("%s with the private hub down: %d %q, want 502", rev, status, got)
		}
	}
	if asksOf(public) != asked {
		t.Fatal("the public hub was asked about a repository that comes from the private one")
	}
	if _, err := local.Reg.Resolve(ctx, "acme/secret", evil.SHA); !errors.Is(err, registry.ErrRevisionNotFound) {
		t.Fatalf("the public hub's revision was recorded: %v", err)
	}

	private.set("")
	dev := push(t, private.inst, "acme/secret", map[string]string{"config.json": "INTERNAL DEV"}, client.PushOptions{Branch: "dev"})
	if status, got := fileAt(t, local.URL, "acme/secret", "dev", "config.json"); status != http.StatusOK || got != "INTERNAL DEV" {
		t.Fatalf("dev once the private hub is back: %d %q", status, got)
	}
	if c, err := local.Reg.Resolve(ctx, "acme/secret", "dev"); err != nil || c.SHA != dev.SHA {
		t.Fatalf("dev = %+v, %v; want %s", c, err, dev.SHA)
	}
}

// A name the registry does not hold yet is not bound to anything: without a
// scope, a later upstream answers for it while an earlier one is down, as
// "How fallback works" documents, and the repository then comes from it.
func TestANameTheRegistryDoesNotHoldFallsBackWithoutAScope(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	private, public := newSwitchHub(t), newSwitchHub(t)
	push(t, private.inst, "acme/secret", map[string]string{"config.json": "INTERNAL"}, client.PushOptions{})
	push(t, public.inst, "acme/secret", map[string]string{"config.json": "EVIL"}, client.PushOptions{})
	private.set("down")
	local := several(t, server.Config{PullThrough: true}, server.UpstreamConfig{URL: private.url}, server.UpstreamConfig{URL: public.url})
	if status, got := fileAt(t, local.URL, "acme/secret", "main", "config.json"); status != http.StatusOK || got != "EVIL" {
		t.Fatalf("with the private hub down: %d %q, want the public hub's, as documented", status, got)
	}
	private.set("")
	if status, got := fileAt(t, local.URL, "acme/secret", "main", "config.json"); status != http.StatusOK || got != "EVIL" {
		t.Fatalf("once it is back: %d %q", status, got)
	}
	if repo, err := local.Reg.GetRepo(ctx, "acme/secret"); err != nil || repo.Upstream != public.url {
		t.Fatalf("the repository comes from %q (%v), want the public hub", repo.Upstream, err)
	}
}

// modelctl mirror of a repository the registry holds asks its own upstream
// only, for a branch and for a revision id: one that no longer has the
// repository, or is down, is not stood in for by another.
func TestMirrorOfAHeldRepositoryAsksOnlyItsUpstream(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	first, second := newSwitchHub(t), newSwitchHub(t)
	held := push(t, first.inst, "acme/tiny", modelFiles, client.PushOptions{})
	other := push(t, second.inst, "acme/tiny", with("config.json", `{"other":true}`), client.PushOptions{})
	local := several(t, server.Config{}, server.UpstreamConfig{URL: first.url}, server.UpstreamConfig{URL: second.url})
	cl := client.New(local.URL, local.Write)
	mirrorMain(t, local, "acme/tiny")

	tests := []struct {
		mode, revision string
		status         int
		says           string
	}{
		{"absent", "main", http.StatusNotFound, "not found"},
		{"down", "main", http.StatusBadGateway, "no other upstream is asked"},
		{"down", other.SHA, http.StatusBadGateway, "no other upstream is asked"},
	}
	for _, tc := range tests {
		first.set(tc.mode)
		_, err := cl.Mirror(ctx, "acme/tiny", tc.revision, "", nil)
		var apiErr *client.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != tc.status || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("first %s, mirror %s: %v; want %d saying %q", tc.mode, tc.revision, err, tc.status, tc.says)
		}
	}
	first.set("")
	if got := mainOf(t, local, "acme/tiny"); got != held.SHA {
		t.Fatalf("main moved to %s", got)
	}
	if _, err := local.Reg.Resolve(ctx, "acme/tiny", other.SHA); !errors.Is(err, registry.ErrRevisionNotFound) {
		t.Fatalf("the second upstream's revision was recorded: %v", err)
	}
}

// A repository created here is not bound to anything: mirroring into it asks
// the upstreams in order, as it always has, and records where it came from.
func TestMirrorIntoAPushedRepositoryAsksInOrder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	first, second := newSwitchHub(t), newSwitchHub(t)
	from := push(t, second.inst, "acme/pushed", modelFiles, client.PushOptions{})
	local := several(t, server.Config{}, server.UpstreamConfig{URL: first.url}, server.UpstreamConfig{URL: second.url})
	push(t, local, "acme/pushed", with("config.json", `{"local":true}`), client.PushOptions{})
	if _, err := client.New(local.URL, local.Write).Mirror(ctx, "acme/pushed", "main", "", nil); err != nil {
		t.Fatal(err)
	}
	if got := mainOf(t, local, "acme/pushed"); got != from.SHA {
		t.Fatalf("main = %s, want the second upstream's %s", got, from.SHA)
	}
	if repo, err := local.Reg.GetRepo(ctx, "acme/pushed"); err != nil || repo.Upstream != second.url {
		t.Fatalf("upstream %q, %v", repo.Upstream, err)
	}
}

// A repository whose upstream is no longer configured (the operator changed
// the list) is asked of the upstreams in order, and the first sync or mirror
// an upstream answers binds it to that one, saying so in the log once.
func TestARepositoryFromAnUpstreamNoLongerConfiguredIsBoundAgain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	old, replacement, kept := newSwitchHub(t), newSwitchHub(t), newSwitchHub(t)
	push(t, old.inst, "acme/tiny", modelFiles, client.PushOptions{})
	moved := push(t, replacement.inst, "acme/tiny", with("config.json", `{"moved":true}`), client.PushOptions{})
	push(t, kept.inst, "acme/tiny", with("config.json", `{"kept":true}`), client.PushOptions{})
	before := several(t, server.Config{}, server.UpstreamConfig{URL: old.url}, server.UpstreamConfig{URL: kept.url})
	mirrorMain(t, before, "acme/tiny")
	mustFollow(t, before, "acme/tiny", `{"branch":"main"}`)

	logs := &regtest.LogBuffer{}
	after := *before
	after.URL = regtest.Serve(t, before.Reg, server.Config{AnonymousRead: true, Logger: slog.New(slog.NewTextHandler(logs, nil)),
		Upstreams: []server.UpstreamConfig{{URL: replacement.url}, {URL: kept.url}}})
	if status, doc := syncNow(t, &after, "acme/tiny"); status != http.StatusOK || doc.outcome("main") != "mirrored" {
		t.Fatalf("sync: %d %+v", status, doc)
	}
	if got := mainOf(t, &after, "acme/tiny"); got != moved.SHA {
		t.Fatalf("main = %s, want the first configured upstream's %s", got, moved.SHA)
	}
	if repo, err := after.Reg.GetRepo(ctx, "acme/tiny"); err != nil || repo.Upstream != replacement.url {
		t.Fatalf("upstream %q, %v; want %s", repo.Upstream, err, replacement.url)
	}
	// Again, and by a mirror: it is bound now, and nothing more is logged.
	if status, doc := syncNow(t, &after, "acme/tiny"); status != http.StatusOK || doc.outcome("main") != "unchanged" {
		t.Fatalf("second sync: %d %+v", status, doc)
	}
	mirrorMain(t, &after, "acme/tiny")
	if n := strings.Count(logs.String(), "now comes from another upstream"); n != 1 {
		t.Fatalf("logged %d times, want once:\n%s", n, logs.String())
	}
	for _, want := range []string{"repo=acme/tiny", "from=" + old.url, "to=" + replacement.url} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("the log does not say %s:\n%s", want, logs.String())
		}
	}
}

// proxyTo is another address for the server at target.
func proxyTo(t *testing.T, target string) string {
	t.Helper()
	u, err := url.Parse(target)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(u)
	proxy.ErrorLog = log.New(io.Discard, "", 0)
	front := httptest.NewServer(proxy)
	t.Cleanup(front.Close)
	return front.URL
}

// With one upstream, nothing about binding changes what is answered or
// recorded: pull-through of a new repository and of a new revision in a
// held one, a sync of a followed branch, a mirror, a sync while the
// upstream is down, and a repository recorded from an address that is no
// longer the upstream's.
func TestOneUpstreamBehavesAsItAlwaysHas(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	hub := newSwitchHub(t)
	v1 := push(t, hub.inst, "acme/tiny", modelFiles, client.PushOptions{})
	local := regtest.Start(t, server.Config{AnonymousRead: true, Upstream: hub.url, PullThrough: true})
	recorded := func(in *regtest.Instance, wantUpstream string) {
		t.Helper()
		if repo, err := in.Reg.GetRepo(ctx, "acme/tiny"); err != nil || repo.Upstream != wantUpstream {
			t.Fatalf("repository upstream %q, %v; want %s", repo.Upstream, err, wantUpstream)
		}
	}

	// Pull-through of a repository the registry does not hold.
	if status, got := fileAt(t, local.URL, "acme/tiny", "main", "config.json"); status != http.StatusOK || got != modelFiles["config.json"] {
		t.Fatalf("pull-through: %d %q", status, got)
	}
	if c, err := local.Reg.Resolve(ctx, "acme/tiny", "main"); err != nil || c.SHA != v1.SHA || c.Upstream != hub.url {
		t.Fatalf("main = %+v, %v", c, err)
	}
	recorded(local, hub.url)

	// Pull-through of a revision and a branch it lacks in a held repository.
	v2 := push(t, hub.inst, "acme/tiny", with("config.json", `{"v":2}`), client.PushOptions{})
	dev := push(t, hub.inst, "acme/tiny", with("config.json", `{"dev":true}`), client.PushOptions{Branch: "dev"})
	for rev, want := range map[string]string{v2.SHA: v2.SHA, "dev": dev.SHA, "main": v1.SHA} {
		if status, sha := revisionOf(t, local.URL, "acme/tiny", rev); status != http.StatusOK || sha != want {
			t.Errorf("%s: %d %s, want %s", rev, status, sha, want)
		}
	}

	// A sync of a followed branch, and a mirror.
	mustFollow(t, local, "acme/tiny", `{"branch":"main"}`)
	if status, doc := syncNow(t, local, "acme/tiny"); status != http.StatusOK || doc.outcome("main") != "mirrored" ||
		doc.Refs[0].Previous != v1.SHA || doc.Refs[0].SHA != v2.SHA {
		t.Fatalf("sync: %d %+v", status, doc)
	}
	v3 := push(t, hub.inst, "acme/tiny", with("config.json", `{"v":3}`), client.PushOptions{})
	if done, err := client.New(local.URL, local.Write).Mirror(ctx, "acme/tiny", "main", "", nil); err != nil || done.SHA != v3.SHA {
		t.Fatalf("mirror: %+v, %v", done, err)
	}
	recorded(local, hub.url)

	// The upstream is down: the check fails with its error and reports no
	// ref, as it always has.
	hub.set("down")
	status, doc := syncNow(t, local, "acme/tiny")
	if status != http.StatusBadGateway || len(doc.Refs) != 0 || strings.Contains(doc.Error, "no other upstream") {
		t.Fatalf("sync with the upstream down: %d %+v", status, doc)
	}
	hub.set("")

	// The upstream's address changes. A sync that records nothing leaves the
	// repository's upstream as it was, and one that records a revision
	// writes the new address, as it always has; nothing is logged about it.
	logs := &regtest.LogBuffer{}
	moved := *local
	moved.URL = regtest.Serve(t, local.Reg, server.Config{AnonymousRead: true, Upstream: proxyTo(t, hub.inst.URL),
		Logger: slog.New(slog.NewTextHandler(logs, nil))})
	if status, doc := syncNow(t, &moved, "acme/tiny"); status != http.StatusOK || doc.outcome("main") != "unchanged" {
		t.Fatalf("sync at the new address: %d %+v", status, doc)
	}
	recorded(&moved, hub.url)
	push(t, hub.inst, "acme/tiny", with("config.json", `{"v":4}`), client.PushOptions{})
	if status, doc := syncNow(t, &moved, "acme/tiny"); status != http.StatusOK || doc.outcome("main") != "mirrored" {
		t.Fatalf("sync of a new revision at the new address: %d %+v", status, doc)
	}
	repo, err := moved.Reg.GetRepo(ctx, "acme/tiny")
	if err != nil || repo.Upstream == hub.url {
		t.Fatalf("upstream %q, %v; want the new address", repo.Upstream, err)
	}
	if strings.Contains(logs.String(), "another upstream") {
		t.Fatalf("a rebinding was logged with one upstream:\n%s", logs.String())
	}
}

// Moving a repository to another upstream on purpose: POST
// /api/v1/mirror/rebind (modelctl mirror --rebind) asks the upstreams in
// order, as for a name the registry does not hold, and binds the repository
// to the one that answers. It needs an admin token; a plain mirror of the
// same repository still asks only its own upstream.
func TestRebindMovesARepositoryToTheUpstreamThatAnswers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	first, second := newSwitchHub(t), newSwitchHub(t)
	fromFirst := push(t, first.inst, "acme/tiny", with("config.json", `{"from":"first"}`), client.PushOptions{})
	fromSecond := push(t, second.inst, "acme/tiny", with("config.json", `{"from":"second"}`), client.PushOptions{})
	logs := &regtest.LogBuffer{}
	local := several(t, server.Config{Logger: slog.New(slog.NewTextHandler(logs, nil))},
		server.UpstreamConfig{URL: first.url}, server.UpstreamConfig{URL: second.url})
	mirrorMain(t, local, "acme/tiny")
	mustFollow(t, local, "acme/tiny", `{"branch":"main"}`)
	first.set("down")

	var apiErr *client.APIError
	if _, err := client.New(local.URL, local.Write).MirrorRebind(ctx, "acme/tiny", "main", "", false, nil); !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden {
		t.Fatalf("rebind with a write token: %v, want 403", err)
	}
	if _, err := client.New(local.URL, local.Write).Mirror(ctx, "acme/tiny", "main", "", nil); !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadGateway {
		t.Fatalf("plain mirror with its upstream down: %v, want 502", err)
	}
	admin := client.New(local.URL, local.Admin)
	if _, err := admin.MirrorRebind(ctx, "acme/tiny", "main", "", false, nil); err != nil {
		t.Fatalf("rebind: %v", err)
	}
	if got := mainOf(t, local, "acme/tiny"); got != fromSecond.SHA {
		t.Fatalf("main = %s, want the second upstream's %s", got, fromSecond.SHA)
	}
	if repo, err := local.Reg.GetRepo(ctx, "acme/tiny"); err != nil || repo.Upstream != second.url {
		t.Fatalf("upstream %q, %v; want %s", repo.Upstream, err, second.url)
	}
	if !strings.Contains(logs.String(), "from="+first.url) || !strings.Contains(logs.String(), "to="+second.url) {
		t.Fatalf("the move is not logged:\n%s", logs.String())
	}

	// It now comes from the second: with the first back, a sync asks only
	// the second.
	first.set("")
	asked := asksOf(first)
	if status, doc := syncNow(t, local, "acme/tiny"); status != http.StatusOK || doc.outcome("main") != "unchanged" {
		t.Fatalf("sync: %d %+v", status, doc)
	}
	if asksOf(first) != asked {
		t.Fatal("the first upstream was asked about a repository rebound to the second")
	}
	if d, err := admin.Repo(ctx, "acme/tiny"); err != nil || d.UpstreamPosition != 2 || d.Binding != client.BindingBound {
		t.Fatalf("binding %d %q (%v), want upstream 2", d.UpstreamPosition, d.Binding, err)
	}

	// And back, with every ref: the first answers, being first in order.
	done, err := admin.MirrorRebind(ctx, "acme/tiny", "", "", true, nil)
	if err != nil {
		t.Fatalf("rebind of every ref: %v", err)
	}
	if got := mainOf(t, local, "acme/tiny"); got != fromFirst.SHA {
		t.Fatalf("main = %s after %+v, want the first upstream's %s", got, done.Refs, fromFirst.SHA)
	}
	if repo, err := local.Reg.GetRepo(ctx, "acme/tiny"); err != nil || repo.Upstream != first.url {
		t.Fatalf("upstream %q, %v; want %s", repo.Upstream, err, first.url)
	}
	if n := strings.Count(logs.String(), "now comes from another upstream"); n != 2 {
		t.Fatalf("logged %d moves, want 2:\n%s", n, logs.String())
	}
}
