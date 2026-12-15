// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package server_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/model-delivery/registry/internal/client"
	"github.com/model-delivery/registry/internal/regtest"
	"github.com/model-delivery/registry/internal/server"
)

// countingHub is an upstream hub that counts what it is asked for.
type countingHub struct {
	inst     *regtest.Instance // the registry playing the upstream
	url      string
	pushed   client.PushResult
	lookups  atomic.Int64  // revision lookups: one per fetch started
	files    atomic.Int64  // file downloads
	hold     chan struct{} // when set, file downloads wait until it is closed
	tampered atomic.Bool   // when set, model.safetensors is served altered
}

func newCountingHub(t *testing.T, cfg server.Config) *countingHub {
	t.Helper()
	h := &countingHub{}
	h.inst, h.url, h.pushed = upstreamHub(t, cfg, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.Contains(r.URL.Path, "/revision/"):
				h.lookups.Add(1)
			case strings.Contains(r.URL.Path, "/resolve/"):
				h.files.Add(1)
				if h.hold != nil {
					select {
					case <-h.hold:
					case <-r.Context().Done():
						return
					}
				}
				if h.tampered.Load() && strings.HasSuffix(r.URL.Path, "/model.safetensors") {
					_, _ = w.Write([]byte("not the real weights"))
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	})
	return h
}

// An upstream whose listing names a path the registry does not accept has
// failed: that is a 502 with the reason, as for a mirror, and not a "not
// found" as if it had no such repository.
func TestPullThroughAnswersAnUnacceptableListingAsTheUpstreamsFailure(t *testing.T) {
	t.Parallel()
	const sha = "0123456789abcdef0123456789abcdef01234567"
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/revision/"):
			_, _ = io.WriteString(w, `{"id":"acme/tiny","sha":"`+sha+`"}`)
		case strings.Contains(r.URL.Path, "/tree/"):
			_, _ = io.WriteString(w, `[{"type":"file","path":"../escape","size":1,"oid":"`+sha+`"}]`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(hub.Close)
	local := regtest.Start(t, server.Config{AnonymousRead: true, Upstream: hub.URL, PullThrough: true})
	for _, path := range []string{"/api/models/acme/tiny/revision/main", "/api/v1/repos/acme/tiny/revisions/main"} {
		resp := do(t, http.MethodGet, local.URL+path, "", nil, nil)
		if msg := body(t, resp); resp.StatusCode != http.StatusBadGateway || !strings.Contains(msg, "could not fetch from upstream") {
			t.Errorf("%s: status %d, %s; want 502 naming the upstream", path, resp.StatusCode, msg)
		}
	}
}

// Each kind of request a client might make first has to trigger the fetch.
func TestPullThroughStartsFromAnyEntryPoint(t *testing.T) {
	t.Parallel()
	hub := newCountingHub(t, server.Config{AnonymousRead: true})
	entry := map[string]string{
		"model info":       "/api/models/acme/tiny/revision/main",
		"model info, bare": "/api/models/acme/tiny",
		"file listing":     "/api/models/acme/tiny/tree/main?recursive=true",
		"file metadata":    "/acme/tiny/resolve/main/config.json",
		"pinned revision":  "/acme/tiny/resolve/" + hub.pushed.SHA + "/config.json",
		"registry API":     "/api/v1/repos/acme/tiny/revisions/main",
	}
	for name, path := range entry {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			local := regtest.Start(t, server.Config{AnonymousRead: true, Upstream: hub.url, PullThrough: true})
			method := http.MethodGet
			if name == "file metadata" {
				method = http.MethodHead
			}
			resp := do(t, method, local.URL+path, "", nil, nil)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status %d (%s)", resp.StatusCode, body(t, resp))
			}
			if _, err := local.Reg.Resolve(context.Background(), "acme/tiny", hub.pushed.SHA); err != nil {
				t.Fatalf("revision was not stored: %v", err)
			}
		})
	}
}

// giveUpOnce sends a GET for url and abandons it once reached reports true,
// which says the request has got as far as the test needs: the upstream has
// been asked, say. It then leaves the request a moment in which a wrong
// answer could arrive. It returns 0 if the request was abandoned unanswered,
// and the status if it was answered.
//
// A client with a fixed timeout would do the same on a quick machine. On a
// slow one the timeout can pass before the request has reached the
// registry, and the test then fails for a fetch that never began.
func giveUpOnce(t *testing.T, url string, reached func() bool) int {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	answered := make(chan int, 1)
	go func() {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			answered <- 0
			return
		}
		_ = resp.Body.Close()
		answered <- resp.StatusCode
	}()
	deadline := time.Now().Add(30 * time.Second)
	for !reached() {
		select {
		case status := <-answered:
			if status == 0 {
				t.Fatalf("GET %s failed before it got as far as the test needs", url)
			}
			return status
		case <-time.After(5 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatalf("GET %s never got as far as the test needs", url)
		}
	}
	select {
	case status := <-answered:
		return status
	case <-time.After(100 * time.Millisecond):
	}
	cancel()
	return <-answered
}

func TestPullThroughSurvivesTheClientLeaving(t *testing.T) {
	t.Parallel()
	hub := newCountingHub(t, server.Config{AnonymousRead: true})
	hub.hold = make(chan struct{})
	local := regtest.Start(t, server.Config{AnonymousRead: true, Upstream: hub.url, PullThrough: true})

	// A client that gives up while the upstream is still holding the file,
	// as a download library does at its timeout.
	if status := giveUpOnce(t, local.URL+"/acme/tiny/resolve/main/config.json", func() bool { return hub.files.Load() > 0 }); status != 0 {
		t.Fatalf("request finished with %d before the upstream released any file", status)
	}

	// The client is gone. The fetch must still complete.
	close(hub.hold)
	deadline := time.Now().Add(10 * time.Second)
	for {
		if c, err := local.Reg.Resolve(context.Background(), "acme/tiny", "main"); err == nil {
			if f, err := local.Reg.File(context.Background(), c, "config.json"); err == nil && !f.Pending {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("the fetch stopped when the client that started it disconnected")
		}
		time.Sleep(20 * time.Millisecond)
	}
	// The retry is answered at once, from the registry.
	lookups, downloads := hub.lookups.Load(), hub.files.Load()
	resp := do(t, http.MethodGet, local.URL+"/acme/tiny/resolve/main/config.json", "", nil, nil)
	if resp.StatusCode != http.StatusOK || hub.lookups.Load() != lookups || hub.files.Load() != downloads {
		t.Fatalf("retry: status %d, upstream lookups %d -> %d, files %d -> %d",
			resp.StatusCode, lookups, hub.lookups.Load(), downloads, hub.files.Load())
	}
}

func TestPullThroughIsOffByDefaultAndHonoursTheAllowList(t *testing.T) {
	t.Parallel()
	hub := newCountingHub(t, server.Config{AnonymousRead: true})
	tests := []struct {
		name   string
		cfg    server.Config
		want   int
		pulled bool
	}{
		{"off by default", server.Config{}, http.StatusNotFound, false},
		{"on, no allow list", server.Config{PullThrough: true}, http.StatusOK, true},
		{"on, repository matches", server.Config{PullThrough: true, PullThroughAllow: []string{"other/*", "acme/*"}}, http.StatusOK, true},
		{"on, repository does not match", server.Config{PullThrough: true, PullThroughAllow: []string{"other/*", "acme/large-*"}}, http.StatusNotFound, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.cfg.AnonymousRead, tc.cfg.Upstream = true, hub.url
			local := regtest.Start(t, tc.cfg)
			before := hub.lookups.Load()
			resp := do(t, http.MethodHead, local.URL+"/acme/tiny/resolve/main/config.json", "", nil, nil)
			if resp.StatusCode != tc.want {
				t.Fatalf("status %d, want %d", resp.StatusCode, tc.want)
			}
			if !tc.pulled {
				// Refused without asking the upstream, and reported the usual way.
				if resp.Header.Get("X-Error-Code") != "RepoNotFound" {
					t.Errorf("error code %q", resp.Header.Get("X-Error-Code"))
				}
				if hub.lookups.Load() != before {
					t.Error("the upstream was contacted for a repository pull-through does not cover")
				}
			}
			_, err := local.Reg.GetRepo(context.Background(), "acme/tiny")
			if (err == nil) != tc.pulled {
				t.Fatalf("repository stored = %v, want %v", err == nil, tc.pulled)
			}
		})
	}
}

func TestPullThroughNeedsReadAccess(t *testing.T) {
	t.Parallel()
	hub := newCountingHub(t, server.Config{AnonymousRead: true})
	local := regtest.Start(t, server.Config{AnonymousRead: false, Upstream: hub.url, PullThrough: true})

	for name, token := range map[string]string{"no token": "", "unknown token": "md_unknown_token_000000000000"} {
		resp := do(t, http.MethodGet, local.URL+"/acme/tiny/resolve/main/config.json", token, nil, nil)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s: status %d", name, resp.StatusCode)
		}
	}
	if hub.lookups.Load() != 0 {
		t.Fatal("a caller without read access made the registry contact the upstream")
	}
	// A read token is enough: fetching is part of reading.
	resp := do(t, http.MethodGet, local.URL+"/acme/tiny/resolve/main/config.json", local.Read, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("read token: status %d", resp.StatusCode)
	}
}

func TestPullThroughWhenUpstreamDoesNotHaveIt(t *testing.T) {
	t.Parallel()
	hub := newCountingHub(t, server.Config{AnonymousRead: true})
	local := regtest.Start(t, server.Config{AnonymousRead: true, Upstream: hub.url, PullThrough: true})

	tests := []struct {
		path, code string
	}{
		{"/acme/absent/resolve/main/config.json", "RepoNotFound"},
		{"/acme/tiny/resolve/no-such-branch/config.json", "RepoNotFound"},
	}
	for _, tc := range tests {
		before := hub.lookups.Load()
		for range 3 {
			resp := do(t, http.MethodHead, local.URL+tc.path, "", nil, nil)
			if resp.StatusCode != http.StatusNotFound || resp.Header.Get("X-Error-Code") != tc.code {
				t.Fatalf("%s: status %d code %q", tc.path, resp.StatusCode, resp.Header.Get("X-Error-Code"))
			}
		}
		// A wrong name asked for three times reaches the upstream once.
		if got := hub.lookups.Load() - before; got != 1 {
			t.Errorf("%s: upstream asked %d times for three requests, want 1", tc.path, got)
		}
	}

	// A file that is not in a revision the registry does hold is a plain
	// 404; it is not a reason to contact the upstream.
	if resp := do(t, http.MethodGet, local.URL+"/acme/tiny/resolve/main/config.json", "", nil, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	before := hub.lookups.Load()
	resp := do(t, http.MethodHead, local.URL+"/acme/tiny/resolve/main/absent.bin", "", nil, nil)
	if resp.StatusCode != http.StatusNotFound || resp.Header.Get("X-Error-Code") != "EntryNotFound" || hub.lookups.Load() != before {
		t.Fatalf("missing file: status %d code %q, upstream lookups %d -> %d",
			resp.StatusCode, resp.Header.Get("X-Error-Code"), before, hub.lookups.Load())
	}
}

func TestPullThroughFromAPrivateUpstream(t *testing.T) {
	t.Parallel()
	hub := newCountingHub(t, server.Config{AnonymousRead: false})

	t.Run("without an upstream token the cause is reported", func(t *testing.T) {
		local := regtest.Start(t, server.Config{AnonymousRead: true, Upstream: hub.url, PullThrough: true})
		resp := do(t, http.MethodGet, local.URL+"/acme/tiny/resolve/main/config.json", "", nil, nil)
		if resp.StatusCode != http.StatusBadGateway || !strings.Contains(body(t, resp), "private or gated") {
			t.Fatalf("status %d", resp.StatusCode)
		}
	})
	t.Run("with the operator's upstream token it works", func(t *testing.T) {
		local := regtest.Start(t, server.Config{AnonymousRead: true, Upstream: hub.url, UpstreamToken: hub.inst.Read, PullThrough: true})
		resp := do(t, http.MethodGet, local.URL+"/acme/tiny/resolve/main/config.json", "", nil, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status %d (%s)", resp.StatusCode, body(t, resp))
		}
	})
}
