// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package e2e

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/model-delivery/registry/internal/client"
	"github.com/model-delivery/registry/internal/regtest"
	"github.com/model-delivery/registry/internal/server"
)

// pushTree pushes files to repo on in and returns what was recorded.
func pushTree(t *testing.T, in *regtest.Instance, repo string, files map[string]string) client.PushResult {
	t.Helper()
	pushed, err := client.New(in.URL, in.Write).Push(context.Background(), regtest.WriteTree(t, files), repo, client.PushOptions{Branch: "main"})
	if err != nil {
		t.Fatal(err)
	}
	return pushed
}

// sameBytes checks that every file of the snapshot is byte for byte what
// was pushed upstream.
func sameBytes(t *testing.T, snapshot string, files map[string]string) {
	t.Helper()
	for p, want := range files {
		got, err := os.ReadFile(filepath.Join(snapshot, filepath.FromSlash(p))) //nolint:gosec // a path the test chose.
		if err != nil || string(got) != want {
			t.Errorf("%s: %d bytes (%v), want the %d bytes pushed upstream", p, len(got), err, len(want))
		}
	}
}

// A registry whose first upstream is stopped: snapshot_download through
// pull-through gets the repository from the second, with the right bytes.
func TestHubClientWithTheFirstUpstreamStopped(t *testing.T) {
	python(t)
	files := map[string]string{
		"config.json":       `{"model_type":"tiny"}`,
		"model.safetensors": strings.Repeat("\x00weights of the second upstream\xff", 60_000),
		"sub/vocab.txt":     "a\nb\n",
	}
	first := regtest.Start(t, server.Config{AnonymousRead: true})
	first.StopServing()
	second := regtest.Start(t, server.Config{AnonymousRead: true})
	pushed := pushTree(t, second, "acme/fallback", files)

	local := regtest.Start(t, server.Config{AnonymousRead: true, PullThrough: true, Upstreams: []server.UpstreamConfig{
		{URL: first.URL}, {URL: second.URL},
	}})
	res := hfDownload(t, local.URL, "acme/fallback", "main", "sub/vocab.txt")
	checkSnapshot(t, local, "acme/fallback", pushed.SHA, res)
	sameBytes(t, res.Snapshot, files)
	c := mustResolve(t, local, "acme/fallback", "main")
	if c.Upstream != second.URL {
		t.Fatalf("the revision came from %q, want the second upstream, %s", c.Upstream, second.URL)
	}
}

// Registries back each other up: registry B lists registry A, then the hub.
// With A stopped, B serves a model only the hub has; with the hub stopped,
// B serves a model only A has.
func TestHubClientThroughAChainOfRegistries(t *testing.T) {
	python(t)
	onlyHub := map[string]string{"config.json": `{"model_type":"hub"}`, "weights.bin": strings.Repeat("hub weights ", 20_000)}
	onlyA := map[string]string{"config.json": `{"model_type":"a"}`, "weights.bin": strings.Repeat("registry A weights ", 20_000)}

	// chain starts a hub, a registry A and a registry B that lists A and
	// then the hub, each holding what it is given.
	chain := func(t *testing.T) (hub, a, b *regtest.Instance, fromHub, fromA client.PushResult) {
		t.Helper()
		hub = regtest.Start(t, server.Config{AnonymousRead: true})
		fromHub = pushTree(t, hub, "hub/model", onlyHub)
		a = regtest.Start(t, server.Config{AnonymousRead: true})
		fromA = pushTree(t, a, "site/model", onlyA)
		b = regtest.Start(t, server.Config{AnonymousRead: true, PullThrough: true, Upstreams: []server.UpstreamConfig{
			{URL: a.URL, Token: a.Read}, {URL: hub.URL},
		}})
		return hub, a, b, fromHub, fromA
	}

	t.Run("registry A stopped", func(t *testing.T) {
		_, a, b, fromHub, _ := chain(t)
		a.StopServing()
		res := hfDownload(t, b.URL, "hub/model", "main", "config.json")
		checkSnapshot(t, b, "hub/model", fromHub.SHA, res)
		sameBytes(t, res.Snapshot, onlyHub)
	})
	t.Run("the hub stopped", func(t *testing.T) {
		hub, a, b, _, fromA := chain(t)
		hub.StopServing()
		res := hfDownload(t, b.URL, "site/model", "main", "config.json")
		checkSnapshot(t, b, "site/model", fromA.SHA, res)
		sameBytes(t, res.Snapshot, onlyA)
		if c := mustResolve(t, b, "site/model", "main"); c.Upstream != a.URL {
			t.Fatalf("the revision came from %q, want registry A, %s", c.Upstream, a.URL)
		}
	})
}
