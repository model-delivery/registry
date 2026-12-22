// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package server_test

import (
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/model-delivery/registry/internal/client"
	"github.com/model-delivery/registry/internal/mirror"
	"github.com/model-delivery/registry/internal/regtest"
	"github.com/model-delivery/registry/internal/server"
)

// Two registries that back each other up: each lists the other first and
// the hub second, with pull-through on (operations.md, "Chaining
// registries").

// lateFront is an address that can be configured as an upstream before the
// registry behind it has been started: two registries that list each other
// each need the other's address first.
func lateFront(t *testing.T) (addr string, bind func(target string)) {
	t.Helper()
	var proxy atomic.Pointer[httputil.ReverseProxy]
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := proxy.Load()
		if p == nil {
			http.Error(w, "not started yet", http.StatusServiceUnavailable)
			return
		}
		p.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	return front.URL, func(target string) {
		u, err := url.Parse(target)
		if err != nil {
			t.Fatal(err)
		}
		p := httputil.NewSingleHostReverseProxy(u)
		p.ErrorLog = log.New(io.Discard, "", 0)
		proxy.Store(p)
	}
}

// mutualPair starts a hub and registries A and B, where A lists B and then
// the hub, and B lists A and then the hub.
func mutualPair(t *testing.T) (hub *switchHub, a, b *regtest.Instance) {
	t.Helper()
	hub = newSwitchHub(t)
	aURL, bindA := lateFront(t)
	b = several(t, server.Config{PullThrough: true}, server.UpstreamConfig{URL: aURL}, server.UpstreamConfig{URL: hub.url})
	a = several(t, server.Config{PullThrough: true}, server.UpstreamConfig{URL: b.URL}, server.UpstreamConfig{URL: hub.url})
	bindA(a.URL)
	return hub, a, b
}

// answeredWithin sends a GET that must be answered in limit, and returns the status
// and the body. A registry that waits on the other, which waits on it, is
// answered only when an upstream timeout ends the wait, a minute later.
func answeredWithin(t *testing.T, limit time.Duration, addr string) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, addr, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("no answer within %s: %v", limit, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("the answer did not arrive within %s: %v", limit, err)
	}
	return resp.StatusCode, string(b)
}

func TestTwoRegistriesThatListEachOther(t *testing.T) {
	t.Parallel()
	const limit = 20 * time.Second

	t.Run("a model only the hub has", func(t *testing.T) {
		t.Parallel()
		hub, _, b := mutualPair(t)
		pushed := push(t, hub.inst, "hub/model", modelFiles, client.PushOptions{})
		status, got := answeredWithin(t, limit, b.URL+"/hub/model/resolve/main/config.json")
		if status != http.StatusOK || got != modelFiles["config.json"] {
			t.Fatalf("status %d, body %q, want the hub's file", status, got)
		}
		if c, err := b.Reg.Resolve(context.Background(), "hub/model", "main"); err != nil || c.SHA != pushed.SHA {
			t.Fatalf("B holds %+v (%v), want revision %s", c, err, pushed.SHA)
		}
	})

	t.Run("a model only the other registry has", func(t *testing.T) {
		t.Parallel()
		hub, a, b := mutualPair(t)
		hub.set("down")
		pushed := push(t, a, "site/model", modelFiles, client.PushOptions{})
		status, got := answeredWithin(t, limit, b.URL+"/site/model/resolve/main/config.json")
		if status != http.StatusOK || got != modelFiles["config.json"] {
			t.Fatalf("status %d, body %q, want registry A's file", status, got)
		}
		if c, err := b.Reg.Resolve(context.Background(), "site/model", "main"); err != nil || c.SHA != pushed.SHA {
			t.Fatalf("B holds %+v (%v), want revision %s", c, err, pushed.SHA)
		}
	})

	t.Run("a file large enough to be sent while it is fetched", func(t *testing.T) {
		t.Parallel()
		hub, a, b := mutualPair(t)
		large := strings.Repeat("weights of a model that has more than a mebibyte ", 30000)
		push(t, hub.inst, "hub/large", map[string]string{"model.safetensors": large}, client.PushOptions{})
		status, got := answeredWithin(t, limit, b.URL+"/hub/large/resolve/main/model.safetensors")
		if status != http.StatusOK || got != large {
			t.Fatalf("status %d, %d bytes, want the file (%d bytes)", status, len(got), len(large))
		}
		// The other registry answers for it as well, by either road.
		if status, got := answeredWithin(t, limit, a.URL+"/hub/large/resolve/main/model.safetensors"); status != http.StatusOK || got != large {
			t.Fatalf("registry A: status %d, %d bytes", status, len(got))
		}
	})

	t.Run("a model nobody has", func(t *testing.T) {
		t.Parallel()
		_, _, b := mutualPair(t)
		if status, _ := answeredWithin(t, limit, b.URL+"/no/such/resolve/main/config.json"); status != http.StatusNotFound {
			t.Fatalf("status %d, want 404", status)
		}
	})
}

// Three registries in a ring, each listing the next and then the hub: the
// question goes all the way round before it comes back to where it began.
func TestThreeRegistriesInARing(t *testing.T) {
	t.Parallel()
	hub := newSwitchHub(t)
	pushed := push(t, hub.inst, "hub/model", modelFiles, client.PushOptions{})
	aURL, bindA := lateFront(t)
	c := several(t, server.Config{PullThrough: true}, server.UpstreamConfig{URL: aURL}, server.UpstreamConfig{URL: hub.url})
	b := several(t, server.Config{PullThrough: true}, server.UpstreamConfig{URL: c.URL}, server.UpstreamConfig{URL: hub.url})
	a := several(t, server.Config{PullThrough: true}, server.UpstreamConfig{URL: b.URL}, server.UpstreamConfig{URL: hub.url})
	bindA(a.URL)
	status, got := answeredWithin(t, 20*time.Second, a.URL+"/hub/model/resolve/main/model.safetensors")
	if status != http.StatusOK || got != modelFiles["model.safetensors"] {
		t.Fatalf("status %d, %d bytes, want the hub's file", status, len(got))
	}
	if held, err := a.Reg.Resolve(context.Background(), "hub/model", "main"); err != nil || held.SHA != pushed.SHA {
		t.Fatalf("A holds %+v (%v), want revision %s", held, err, pushed.SHA)
	}
}

// What a request's X-Registry-Via does to it. The header is the caller's
// to write: a chain that cannot be one is ignored, and one as long as a
// chain may get is treated as a request that has come back, which is
// answered from what the registry holds and fetches nothing.
func TestARequestThatCameBackIsAnsweredFromWhatIsHeld(t *testing.T) {
	t.Parallel()
	hub := newSwitchHub(t)
	push(t, hub.inst, "hub/model", modelFiles, client.PushOptions{})
	local := several(t, server.Config{PullThrough: true}, server.UpstreamConfig{URL: hub.url})
	full := strings.TrimSuffix(strings.Repeat("r,", mirror.MaxVia), ",")
	via := func(chain string) map[string]string { return map[string]string{mirror.ViaHeader: chain} }
	file := "/resolve/main/config.json"

	// Not held: the hub is not asked, so there is nothing to answer with.
	if resp := do(t, http.MethodGet, local.URL+"/hub/model"+file, "", nil, via(full)); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("a request that came back for a repository not held: %d, want 404", resp.StatusCode)
	}
	if _, err := local.Reg.Resolve(context.Background(), "hub/model", "main"); err == nil {
		t.Fatal("the request that came back recorded the revision")
	}
	// A header that is not a chain changes nothing, and neither does a
	// chain of other registries.
	for _, chain := range []string{"not a chain!", "another-registry"} {
		if resp := do(t, http.MethodHead, local.URL+"/hub/model"+file, "", nil, via(chain)); resp.StatusCode != http.StatusOK {
			t.Fatalf("with %s %q: %d, want 200", mirror.ViaHeader, chain, resp.StatusCode)
		}
	}
	// Listed and not fetched: a request that came back does not fetch it,
	// and the next request does.
	resp := do(t, http.MethodGet, local.URL+"/hub/model"+file, "", nil, via(full))
	if resp.StatusCode != http.StatusNotFound || resp.Header.Get("X-Error-Code") != "EntryNotFound" {
		t.Fatalf("a request that came back for a file not fetched: %d %q, want 404 EntryNotFound", resp.StatusCode, resp.Header.Get("X-Error-Code"))
	}
	if resp := do(t, http.MethodGet, local.URL+"/hub/model"+file, "", nil, nil); resp.StatusCode != http.StatusOK || body(t, resp) != modelFiles["config.json"] {
		t.Fatalf("the next request: %d", resp.StatusCode)
	}
	// Held: served as to anyone.
	if resp := do(t, http.MethodGet, local.URL+"/hub/model"+file, "", nil, via(full)); resp.StatusCode != http.StatusOK || body(t, resp) != modelFiles["config.json"] {
		t.Fatalf("a request that came back for a stored file: %d", resp.StatusCode)
	}
}

// Both registries are asked for the same model at the same moment. Each
// asks the other before either has an answer, so each has a job of its own
// in flight when the other's question arrives. The question must not join
// that job, which is waiting for the one who asks.
func TestTwoRegistriesAskedAtOnce(t *testing.T) {
	t.Parallel()
	hub := newSwitchHub(t)
	large := strings.Repeat("weights of a model that has more than a mebibyte ", 30000)
	push(t, hub.inst, "hub/model", map[string]string{"model.safetensors": large}, client.PushOptions{})

	// meet holds the first question to each registry until both have one.
	var both sync.WaitGroup
	both.Add(2)
	meet := func(bindTo *atomic.Pointer[httputil.ReverseProxy]) string {
		var first sync.Once
		front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			first.Do(func() { both.Done(); both.Wait() })
			bindTo.Load().ServeHTTP(w, r)
		}))
		t.Cleanup(front.Close)
		return front.URL
	}
	var toA, toB atomic.Pointer[httputil.ReverseProxy]
	aFront, bFront := meet(&toA), meet(&toB)
	a := several(t, server.Config{PullThrough: true}, server.UpstreamConfig{URL: bFront}, server.UpstreamConfig{URL: hub.url})
	b := several(t, server.Config{PullThrough: true}, server.UpstreamConfig{URL: aFront}, server.UpstreamConfig{URL: hub.url})
	for in, p := range map[*regtest.Instance]*atomic.Pointer[httputil.ReverseProxy]{a: &toA, b: &toB} {
		u, err := url.Parse(in.URL)
		if err != nil {
			t.Fatal(err)
		}
		proxy := httputil.NewSingleHostReverseProxy(u)
		proxy.ErrorLog = log.New(io.Discard, "", 0)
		p.Store(proxy)
	}
	var wg sync.WaitGroup
	for _, in := range []*regtest.Instance{a, b} {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, in.URL+"/hub/model/resolve/main/model.safetensors", nil)
			if err != nil {
				t.Error(err)
				return
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Errorf("no answer: %v", err)
				return
			}
			defer func() { _ = resp.Body.Close() }()
			got, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != http.StatusOK || string(got) != large {
				t.Errorf("status %d, %d bytes (%v), want the file", resp.StatusCode, len(got), err)
			}
		})
	}
	wg.Wait()
}

// A client can write a chain so long that the next registry takes the
// question for one that has come back and answers "not found". That answer
// is for that request alone.
func TestAForgedChainHidesNothingFromOthers(t *testing.T) {
	t.Parallel()
	hub := newSwitchHub(t)
	push(t, hub.inst, "hub/model", modelFiles, client.PushOptions{})
	b := several(t, server.Config{PullThrough: true}, server.UpstreamConfig{URL: hub.url})
	a := several(t, server.Config{PullThrough: true}, server.UpstreamConfig{URL: b.URL})
	file := a.URL + "/hub/model/resolve/main/config.json"
	forged := map[string]string{mirror.ViaHeader: strings.TrimSuffix(strings.Repeat("r,", mirror.MaxVia-1), ",")}
	if resp := do(t, http.MethodGet, file, "", nil, forged); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("the forged request: %d, want 404", resp.StatusCode)
	}
	if resp := do(t, http.MethodGet, file, "", nil, nil); resp.StatusCode != http.StatusOK || body(t, resp) != modelFiles["config.json"] {
		t.Fatalf("the next request, without the chain: %d, want the file", resp.StatusCode)
	}
}

// A file asked for by revision id may be kept by a shared cache only where
// anyone may read it.
func TestOnlyAnOpenRegistrysFilesArePubliclyCacheable(t *testing.T) {
	t.Parallel()
	for _, open := range []bool{true, false} {
		in := regtest.Start(t, server.Config{AnonymousRead: open})
		pushed := push(t, in, "acme/tiny", modelFiles, client.PushOptions{})
		resp := do(t, http.MethodGet, in.URL+"/acme/tiny/resolve/"+pushed.SHA+"/config.json", in.Read, nil, nil)
		want := map[bool]string{true: "public", false: "private"}[open] + ", max-age=31536000, immutable"
		if got := resp.Header.Get("Cache-Control"); resp.StatusCode != http.StatusOK || got != want {
			t.Errorf("open %v: status %d, Cache-Control %q, want %q", open, resp.StatusCode, got, want)
		}
	}
}
