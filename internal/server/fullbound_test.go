// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package server_test

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/model-delivery/registry/internal/client"
	"github.com/model-delivery/registry/internal/regtest"
	"github.com/model-delivery/registry/internal/server"
)

// With a bound on what the registry stores, pull-through refuses a fetch
// that would pass it, with a status Hugging Face clients do not retry and a
// message that says what to do. What is stored is still served, uploads are
// not refused, and the bound is checked against a count of the database
// that is kept for a while, not taken again for every request.
func TestPullThroughStopsAtTheTotalBound(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	var clock atomic.Int64
	clock.Store(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC).UnixNano())
	now := func() time.Time { return time.Unix(0, clock.Load()).UTC() }
	later := func() { clock.Add(int64(time.Minute)) } // past the time a count is kept

	small := len(modelFiles["tokenizer/vocab.txt"]) + len(modelFiles["config.json"])
	large := len(modelFiles["model.safetensors"])
	bound := int64(small + large - 1) // room for the small files, or for the large one alone
	hub := newCountingHub(t, server.Config{AnonymousRead: true})
	local := regtest.Start(t, server.Config{AnonymousRead: true, Upstream: hub.url, PullThrough: true,
		PullThroughMaxTotalBytes: bound, Now: now})

	get := func(path string) *http.Response {
		t.Helper()
		return do(t, http.MethodGet, local.URL+"/acme/tiny/resolve/main/"+path, "", nil, nil)
	}
	refused := func(when string) {
		t.Helper()
		resp := get("model.safetensors")
		msg := resp.Header.Get("X-Error-Message")
		_ = body(t, resp)
		if resp.StatusCode != http.StatusInsufficientStorage || !strings.Contains(msg, "registry full") ||
			!strings.Contains(msg, "modelctl gc") || !strings.Contains(msg, "REGISTRY_PULL_THROUGH_MAX_TOTAL_BYTES") {
			t.Fatalf("%s: status %d, message %q; want 507 saying the registry is full and what to do", when, resp.StatusCode, msg)
		}
		if resp.Header.Get("Retry-After") != "" {
			t.Fatalf("%s: a Retry-After on a refusal that waits for an operator", when)
		}
	}

	for _, path := range []string{"tokenizer/vocab.txt", "config.json"} {
		if resp := get(path); resp.StatusCode != http.StatusOK || body(t, resp) != modelFiles[path] {
			t.Fatalf("GET %s under the bound: status %d", path, resp.StatusCode)
		}
	}
	files := hub.files.Load()
	refused("past the bound")
	if hub.files.Load() != files {
		t.Fatal("the refused file was fetched from the upstream")
	}

	// What is stored is served, and what is listed is described.
	if resp := get("tokenizer/vocab.txt"); resp.StatusCode != http.StatusOK || body(t, resp) != modelFiles["tokenizer/vocab.txt"] {
		t.Fatalf("a stored file, with the registry full: status %d", resp.StatusCode)
	}
	if head := do(t, http.MethodHead, local.URL+"/acme/tiny/resolve/main/model.safetensors", "", nil, nil); head.StatusCode != http.StatusOK {
		t.Fatalf("HEAD of a listed file, with the registry full: status %d", head.StatusCode)
	}

	// An upload is not refused, and is counted once the count is taken again.
	push(t, local, "acme/own", map[string]string{"weights.bin": strings.Repeat("own", large)}, client.PushOptions{})
	later()
	refused("after an upload")

	// Space freed is seen at the next count, not at once.
	for _, repo := range []string{"acme/own", "acme/tiny"} {
		if _, err := local.Reg.DeleteRepo(ctx, repo); err != nil {
			t.Fatal(err)
		}
	}
	refused("after deletes, before the next count")
	later()
	if resp := get("model.safetensors"); resp.StatusCode != http.StatusOK || body(t, resp) != modelFiles["model.safetensors"] {
		t.Fatalf("after the space was freed and counted: status %d", resp.StatusCode)
	}

	metrics := body(t, do(t, http.MethodGet, local.URL+"/metrics", "", nil, nil))
	if !strings.Contains(metrics, "\nmodelregistry_pullthrough_refused_full_total 3\n") {
		t.Fatalf("the refusals were not counted:\n%s", grepLines(metrics, "refused_full"))
	}
}

// grepLines is the lines of s that contain sub.
func grepLines(s, sub string) string {
	var out []string
	for line := range strings.Lines(s) {
		if strings.Contains(line, sub) {
			out = append(out, line)
		}
	}
	return strings.Join(out, "")
}

// Without a bound nothing is refused, however much is stored: the default.
func TestPullThroughHasNoTotalBoundByDefault(t *testing.T) {
	t.Parallel()
	hub := newCountingHub(t, server.Config{AnonymousRead: true})
	local := regtest.Start(t, server.Config{AnonymousRead: true, Upstream: hub.url, PullThrough: true})
	push(t, local, "acme/own", map[string]string{"weights.bin": strings.Repeat("own", 100_000)}, client.PushOptions{})
	resp := do(t, http.MethodGet, local.URL+"/acme/tiny/resolve/main/model.safetensors", "", nil, nil)
	if resp.StatusCode != http.StatusOK || body(t, resp) != modelFiles["model.safetensors"] {
		t.Fatalf("status %d", resp.StatusCode)
	}
}
